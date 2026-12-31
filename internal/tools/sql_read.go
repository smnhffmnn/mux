package tools

import (
	"context"
	"database/sql"
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/telemetry"
)

// The query tool of a database connection is declared as reading: clients are
// told so, and the journal files its calls under "read". What makes that true
// is the database, not a reading of the statement by mux — every attempt to
// tell from its text what a statement does was got around with a comment or
// a quote the dialect reads differently.
//
//   - MariaDB and PostgreSQL run the statement in a read-only transaction
//     (queryReadOnly), where the server refuses whatever would change data:
//     WITH … DELETE, EXPLAIN ANALYZE DELETE and SELECT … INTO begin like a
//     read and are none.
//   - One statement per call. On PostgreSQL the statement is prepared, and
//     the server refuses to prepare more than one — a text sent as it is
//     would run what follows a semicolon too, and "COMMIT;" would end the
//     transaction first. The MariaDB driver sends one statement by default
//     and is not told otherwise; ClickHouse takes one.
//   - MariaDB writes the result of a SELECT to a file on the server with
//     INTO OUTFILE, transaction or not. A text that holds the word is
//     refused, wherever it stands (writesServerFile).
//   - That the statement begins like one that reads (isReadQuery) is a
//     courtesy to the agent — "use execute for modifications". On
//     ClickHouse, which has no transaction to run a query in, it is the
//     guard, together with one rule for the one statement that begins
//     like a read and writes: WITH … INSERT (insertBehindWith).
//
// What remains is what a database lets a reader do besides reading — a
// function with a side effect, called in a SELECT. That is a matter of the
// privileges of the account the connection uses.

// writesServerFile reports whether a statement names the clause with which
// MariaDB writes a result to a file on the database server. It looks at the
// raw text and takes the word anywhere — in a comment, in a string: telling
// where a comment ends is the reading that cannot be relied on, and a query
// that merely mentions the word is rare enough to be asked to go another
// way.
func writesServerFile(statement string) bool {
	upper := strings.ToUpper(statement)
	return strings.Contains(upper, "OUTFILE") || strings.Contains(upper, "DUMPFILE")
}

// queryReadOnly runs a statement in a read-only transaction and returns its
// rows and the function that ends everything it opened. With prepared set
// the statement is prepared first, which is how PostgreSQL is kept to one
// statement.
func queryReadOnly(ctx context.Context, db transactor, statement string, prepared bool) (*sql.Rows, func(), error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("read-only transaction: %w", err)
	}
	if !prepared {
		rows, err := tx.QueryContext(ctx, statement)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		return rows, func() {
			_ = rows.Close()
			_ = tx.Rollback()
		}, nil
	}
	stmt, err := tx.PrepareContext(ctx, statement)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		return nil, nil, err
	}
	return rows, func() {
		_ = rows.Close()
		_ = stmt.Close()
		_ = tx.Rollback()
	}, nil
}

// readRows reads every row of a result. A result that breaks off on the way —
// the connection dropped, the server cancelled the statement, a value that
// cannot be read — is an error, not a shorter result: the agent would
// otherwise take the rows that happened to arrive for all there are.
func readRows(rows *sql.Rows) ([]map[string]any, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("columns error: %w", err)
	}
	results := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return results, fmt.Errorf("scan error: %w", err)
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = jsonValue(values[i])
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return results, fmt.Errorf("result incomplete after %d rows: %w", len(results), err)
	}
	return results, nil
}

// jsonValue turns a value a driver returned into one JSON can hold. Bytes
// are text; a number that is not one — the average of no rows, a division
// by zero — is named, where encoding/json would refuse the whole result.
func jsonValue(v any) any {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Sprint(x)
		}
	case float32:
		if f := float64(x); math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Sprint(x)
		}
	case nil, string, bool, int64, int32, int, uint64, time.Time:
	case json.Marshaler, encoding.TextMarshaler, fmt.Stringer:
		// A type that says how it is written — an IP address, a UUID, a
		// decimal — is written that way.
	default:
		// A list or a map of a column type that has them — ClickHouse
		// arrays: the same rule for what is inside. Only where a number
		// that is none can be inside; a list of bytes or of addresses
		// stays what the driver made it.
		rv := reflect.ValueOf(v)
		for rv.Kind() == reflect.Pointer && !rv.IsNil() {
			rv = rv.Elem()
		}
		switch rv.Kind() {
		case reflect.Float32, reflect.Float64:
			return jsonValue(rv.Float())
		case reflect.Slice, reflect.Array:
			if !mayHoldFloat(rv.Type().Elem()) {
				return v
			}
			out := make([]any, rv.Len())
			for i := range out {
				out[i] = jsonValue(rv.Index(i).Interface())
			}
			return out
		case reflect.Map:
			if rv.Type().Key().Kind() != reflect.String || !mayHoldFloat(rv.Type().Elem()) {
				return v
			}
			out := make(map[string]any, rv.Len())
			for it := rv.MapRange(); it.Next(); {
				out[it.Key().String()] = jsonValue(it.Value().Interface())
			}
			return out
		}
	}
	return v
}

// finishRows reads the rows of a statement, records on its operation how
// many there were and whether they are all there, and returns the result for
// the agent.
func finishRows(rows *sql.Rows, op *telemetry.Operation) *mcp.CallToolResult {
	results, err := readRows(rows)
	op.RowsReturned(int64(len(results)))
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(err.Error())
	}
	data, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("result cannot be written as JSON: %v", err))
	}
	op.End(nil)
	return mcp.NewToolResultText(string(data))
}

// finishNames is finishRows for a result of one column of names, returned as
// a list.
func finishNames(rows *sql.Rows, op *telemetry.Operation) *mcp.CallToolResult {
	names := []string{}
	var err error
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			err = fmt.Errorf("scan error: %w", err)
			break
		}
		names = append(names, name)
	}
	if err == nil {
		if rowsErr := rows.Err(); rowsErr != nil {
			err = fmt.Errorf("result incomplete after %d rows: %w", len(names), rowsErr)
		}
	}
	op.RowsReturned(int64(len(names)))
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(err.Error())
	}
	op.End(nil)
	data, _ := json.Marshal(names)
	return mcp.NewToolResultText(string(data))
}

// transactor is what begins a transaction: a pool, or one connection of it.
type transactor interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// mayHoldFloat reports whether a value of type t can hold a float somewhere
// inside it.
func mayHoldFloat(t reflect.Type) bool {
	for depth := 0; depth < 8; depth++ {
		switch t.Kind() {
		case reflect.Float32, reflect.Float64, reflect.Interface:
			return true
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return false
		}
	}
	return false
}
