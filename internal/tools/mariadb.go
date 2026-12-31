package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// mariadbDialerSeq generates unique network names for mysql.RegisterDialContext.
var mariadbDialerSeq atomic.Int64

type MariaDB struct {
	db       *sql.DB
	readOnly bool

	// What the statements of this connection are recorded under.
	database string
	host     string
	port     int
}

func NewMariaDB(conn config.Connection, dialer Dialer) (*MariaDB, error) {
	networkName := "tcp"
	if dialer != nil {
		d := dialer // capture for closure
		networkName = fmt.Sprintf("wg-mux-%d", mariadbDialerSeq.Add(1))
		mysql.RegisterDialContext(networkName, func(ctx context.Context, addr string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", addr)
		})
	}

	// The parts of the connection go into a structure, not into a text
	// that is parsed again: a database name is what its owner typed — or
	// what an agent passed to connection_add — and "db?allowAllFiles=true"
	// in a DSN would be an option, with which a server may ask the driver
	// for any file mux can read.
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = conn.User, conn.Password
	cfg.Net, cfg.Addr = networkName, net.JoinHostPort(bareHost(conn.Host), strconv.Itoa(conn.Port))
	cfg.DBName = conn.Database
	cfg.ParseTime = true
	cfg.Timeout = 10 * time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("open mariadb: %w", err)
	}
	db := sql.OpenDB(connector)

	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &MariaDB{db: db, readOnly: conn.ReadOnly, database: conn.Database, host: conn.Host, port: conn.Port}, nil
}

// startStatement opens the operation of one statement.
func (m *MariaDB) startStatement(ctx context.Context, statement string) (context.Context, *telemetry.Operation) {
	return telemetry.StartDB(ctx, telemetry.DBMariaDB, m.database, m.host, m.port, statement)
}

func (m *MariaDB) Tools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("query",
				mcp.WithDescription("Execute a read-only SQL query against MariaDB and return results as JSON. Use for SELECT, SHOW, DESCRIBE, EXPLAIN."),
				mcp.WithString("query", mcp.Required(), mcp.Description("SQL SELECT query to execute")),
			),
			Handler: m.handleQuery,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("execute",
				mcp.WithDescription("Execute a write SQL statement against MariaDB (INSERT, UPDATE, DELETE). Returns affected rows count. Also runs what query refuses because it writes or locks — SELECT … FOR UPDATE, a function or sequence that writes, EXPLAIN of a write — and returns its rows as JSON, as it does for a write with RETURNING and for CHECK, ANALYZE, CHECKSUM, OPTIMIZE and REPAIR TABLE."),
				mcp.WithString("query", mcp.Required(), mcp.Description("SQL statement to execute")),
			),
			Handler: m.handleExecute,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("list_tables",
				mcp.WithDescription("List all tables in the configured MariaDB database."),
			),
			Handler: m.handleListTables,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("describe_table",
				mcp.WithDescription("Show the schema of a MariaDB table including columns, types, nullability, keys, defaults, and extra info."),
				mcp.WithString("table", mcp.Required(), mcp.Description("Table name to describe")),
			),
			Handler: m.handleDescribeTable,
			Access:  AccessRead,
		},
	}
}

func (m *MariaDB) handleQuery(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError("query parameter is required"), nil
	}

	if !isReadQuery(query) {
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "only SELECT/SHOW/DESCRIBE/EXPLAIN queries allowed; use execute for modifications"), nil
	}
	if writesServerFile(query) {
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "a statement that names OUTFILE or DUMPFILE is not run by the query tool: with INTO it writes a file on the database server"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// On a connection that may write, an agent can have begun a
	// transaction through execute. Beginning another commits it: its
	// changes would be committed by a SELECT, and its ROLLBACK afterwards
	// would undo nothing. So the session is looked at first, and the
	// statement then runs in that same session. A read-only connection has
	// no way to open a transaction and is not asked.
	var session transactor = m.db
	if !m.readOnly {
		conn, open, err := m.session(ctx)
		if err != nil {
			_, op := m.startStatement(ctx, query)
			op.End(err)
			return mcp.NewToolResultError(fmt.Sprintf("query error: %v", err)), nil
		}
		defer conn.Close()
		if open {
			return mcp.NewToolResultError("query error: a transaction is open on this connection (begun through execute). query runs in a read-only transaction of its own, and beginning it would commit yours. End yours first (COMMIT or ROLLBACK through execute), or run the statement through execute, which returns its rows"), nil
		}
		session = conn
	}

	ctx, op := m.startStatement(ctx, query)
	rows, done, err := queryReadOnly(ctx, session, query, false)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("query error: %v%s", err, m.readOnlyHint(err))), nil
	}
	defer done()

	return finishRows(rows, op), nil
}

func (m *MariaDB) handleExecute(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError("query parameter is required"), nil
	}

	if m.readOnly {
		return telemetry.Refuse(ctx, telemetry.RefusedReadOnly, "MariaDB is configured in read-only mode"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	ctx, op := m.startStatement(ctx, query)
	if returnsRows(query) {
		// A statement that returns rows and that query does not run,
		// because query runs read-only: a SELECT that locks, a function or
		// a sequence that writes, the EXPLAIN of a write. On a connection
		// that may write, this is where it goes — recorded as a write.
		rows, err := m.db.QueryContext(ctx, query)
		if err != nil {
			op.End(err)
			return mcp.NewToolResultError(fmt.Sprintf("execute error: %v", err)), nil
		}
		columns, _ := rows.Columns()
		results, err := readRows(rows)
		// The error of a statement may arrive behind its rows; closing is
		// what reads it.
		if cerr := rows.Close(); err == nil {
			err = cerr
		}
		if err == nil && len(columns) == 0 {
			// It ran and had nothing to return. An empty list would read
			// as a question without an answer.
			op.End(nil)
			return mcp.NewToolResultText("Statement executed. It returned no rows."), nil
		}
		op.RowsReturned(int64(len(results)))
		if err != nil {
			op.End(err)
			return mcp.NewToolResultError(fmt.Sprintf("execute error: %v", err)), nil
		}
		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			op.End(err)
			return mcp.NewToolResultError(fmt.Sprintf("result cannot be written as JSON: %v", err)), nil
		}
		op.End(nil)
		return mcp.NewToolResultText(string(data)), nil
	}
	result, err := m.db.ExecContext(ctx, query)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("execute error: %v", err)), nil
	}

	affected, _ := result.RowsAffected()
	lastID, _ := result.LastInsertId()
	op.RowsAffected(affected)
	op.End(nil)

	return mcp.NewToolResultText(fmt.Sprintf("Rows affected: %d, Last insert ID: %d", affected, lastID)), nil
}

func (m *MariaDB) handleListTables(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	const statement = "SHOW TABLES"
	ctx, op := m.startStatement(ctx, statement)
	rows, err := m.db.QueryContext(ctx, statement)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error listing tables: %v", err)), nil
	}
	defer rows.Close()

	return finishNames(rows, op), nil
}

func (m *MariaDB) handleDescribeTable(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	table, err := req.RequireString("table")
	if err != nil {
		return mcp.NewToolResultError("table parameter is required"), nil
	}

	if strings.ContainsAny(table, "`;'\"\\") {
		return mcp.NewToolResultError("invalid table name"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	statement := "DESCRIBE `" + table + "`"
	ctx, op := m.startStatement(ctx, statement)
	rows, err := m.db.QueryContext(ctx, statement)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error describing table: %v", err)), nil
	}
	defer rows.Close()

	return finishRows(rows, op), nil
}

func (m *MariaDB) Close() error {
	return m.db.Close()
}

// inTransactionProbe asks the session whether a transaction is open in it.
// MariaDB answers; MySQL has no such variable, and the look is skipped
// there.
const inTransactionProbe = "SELECT @@in_transaction"

// session returns one connection of the pool and whether a transaction is
// open in it. The look is at the session, like the handshake, and is not an
// operation of the call.
//
// A connection the pool hands out may be dead — closed by the server or by
// a tunnel while it lay idle — and the pool retries only what is asked of
// the pool itself, not of one connection of it. The look is the first use of
// the connection, so it is where that shows: a connection that fails it is
// given back, and the next is tried.
func (m *MariaDB) session(ctx context.Context) (conn *sql.Conn, open bool, err error) {
	for attempt := 0; attempt < 3; attempt++ {
		if conn, err = m.db.Conn(ctx); err != nil {
			return nil, false, err
		}
		var answer sql.NullInt64
		if err = conn.QueryRowContext(ctx, inTransactionProbe).Scan(&answer); err == nil {
			return conn, answer.Int64 == 1, nil
		}
		var refused *mysql.MySQLError
		if errors.As(err, &refused) {
			// The server answered, and has no such variable: MySQL.
			return conn, false, nil
		}
		conn.Close()
		if ctx.Err() != nil {
			break
		}
	}
	return nil, false, err
}

// rowsStatement is what a statement that returns rows begins with, behind
// comments and brackets.
var rowsStatement = regexp.MustCompile(`(?i)^(?:\s|\(|--[^\n]*(?:\n|$)|#[^\n]*(?:\n|$)|/\*[\s\S]*?\*/)*(select|show|describe|desc|explain|with|table|values|analyze|check|checksum|optimize|repair)\b`)

var (
	returningClause = regexp.MustCompile(`(?i)\breturning\b`)
	quotedName      = regexp.MustCompile("`[^`]*`")
)

// returnsRows reports whether execute should hand back the rows of a
// statement in place of a count: it begins like a statement that has one
// result of rows, or it is a write that returns what it wrote (INSERT …
// RETURNING). The word is looked for in the whole statement without its
// literals, its comments and its quoted names: "VALUES ('returning
// customer')" is an ordinary write, and answering it with an empty list
// would invite doing it again.
//
// The statements that look after a table (ANALYZE, CHECK, CHECKSUM,
// OPTIMIZE, REPAIR) answer with a table of their own, which is the only
// place their verdict stands. A procedure (CALL) stays a statement that
// answers with a count: it may return several results or fail behind the
// first, and only the path that reads none of them reports that rightly.
func returnsRows(q string) bool {
	if rowsStatement.MatchString(q) {
		return true
	}
	return returningClause.MatchString(quotedName.ReplaceAllString(redact.SQLWhole(redact.MariaDB, q), ""))
}

// bareHost returns a host without the brackets an IPv6 address is written
// in where a port follows: both spellings mean the same host.
func bareHost(host string) string {
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

func isReadQuery(q string) bool {
	trimmed := strings.TrimSpace(strings.ToUpper(q))
	return strings.HasPrefix(trimmed, "SELECT") ||
		strings.HasPrefix(trimmed, "SHOW") ||
		strings.HasPrefix(trimmed, "DESCRIBE") ||
		strings.HasPrefix(trimmed, "EXPLAIN") ||
		strings.HasPrefix(trimmed, "WITH") // CTEs
}

// readOnlyHint is what follows the error of a statement the read-only
// transaction of query turned away: where such a statement goes.
func (m *MariaDB) readOnlyHint(err error) string {
	var my *mysql.MySQLError
	if !errors.As(err, &my) || my.Number != 1792 {
		return ""
	}
	if m.readOnly {
		return "\nquery runs read-only, and this connection is configured read-only: the statement writes or locks and cannot be run here"
	}
	return "\nquery runs read-only: a statement that writes or locks — SELECT … FOR UPDATE, a function or sequence that writes, EXPLAIN of a write — goes to execute"
}
