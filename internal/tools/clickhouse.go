package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

type ClickHouse struct {
	db              *sql.DB
	defaultDatabase string

	// Where the statements of this connection are recorded as going.
	host string
	port int
}

func NewClickHouse(conn config.Connection, dialer Dialer) (*ClickHouse, error) {
	db := OpenClickHouseDB(conn, dialer)
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &ClickHouse{db: db, defaultDatabase: conn.Database, host: conn.Host, port: conn.Port}, nil
}

// startStatement opens the operation of one statement. database is the one
// the statement is about where the tool knows it, else the connection's
// default — a query may name any other.
func (c *ClickHouse) startStatement(ctx context.Context, database, statement string) (context.Context, *telemetry.Operation) {
	if database == "" {
		database = c.defaultDatabase
	}
	return telemetry.StartDB(ctx, telemetry.DBClickHouse, database, c.host, c.port, statement)
}

// OpenClickHouseDB creates a *sql.DB using clickhouse.OpenDB with explicit
// protocol selection. Port 8123/8443 → HTTP, otherwise native TCP.
func OpenClickHouseDB(conn config.Connection, dialer Dialer) *sql.DB {
	proto := clickhouse.Native
	if conn.Port == 8123 || conn.Port == 8443 {
		proto = clickhouse.HTTP
	}

	opts := &clickhouse.Options{
		Addr: []string{net.JoinHostPort(bareHost(conn.Host), strconv.Itoa(conn.Port))},
		Auth: clickhouse.Auth{
			Database: conn.Database,
			Username: conn.User,
			Password: conn.Password,
		},
		Protocol:    proto,
		DialTimeout: 10 * time.Second,
		TLS:         nil,
	}

	if dialer != nil {
		opts.DialContext = func(ctx context.Context, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		}
	}

	return clickhouse.OpenDB(opts)
}

func (c *ClickHouse) Tools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("query",
				mcp.WithDescription("Execute a read-only SQL query against ClickHouse and return results as JSON. Use fully qualified names (database.table) to query across databases."),
				mcp.WithString("query", mcp.Required(), mcp.Description("SQL SELECT query to execute")),
			),
			Handler: c.handleQuery,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_databases",
				mcp.WithDescription("List all databases on the ClickHouse server."),
			),
			Handler: c.handleListDatabases,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_tables",
				mcp.WithDescription("List tables in a ClickHouse database. If no database is specified, lists tables across all non-system databases."),
				mcp.WithString("database", mcp.Description("Database name to list tables from. Omit to list tables from all databases.")),
			),
			Handler: c.handleListTables,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("describe_table",
				mcp.WithDescription("Show the schema of a ClickHouse table including columns, types, default expressions, and comments. Supports 'database.table' notation."),
				mcp.WithString("table", mcp.Required(), mcp.Description("Table name, optionally qualified as 'database.table'")),
			),
			Handler: c.handleDescribeTable,
			Access:  AccessRead,
		},
	}
}

func (c *ClickHouse) handleQuery(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError("query parameter is required"), nil
	}

	if !isReadQuery(query) {
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "only SELECT queries are allowed"), nil
	}
	if insertBehindWith(query) {
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "a statement that begins with WITH and names INSERT is not run by the query tool: ClickHouse takes a WITH clause in front of an INSERT"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	ctx, op := c.startStatement(ctx, "", query)
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("query error: %v", err)), nil
	}
	defer rows.Close()

	return finishRows(rows, op), nil
}

func (c *ClickHouse) handleListDatabases(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	const statement = "SELECT name, engine, comment FROM system.databases ORDER BY name"
	ctx, op := c.startStatement(ctx, "", statement)
	rows, err := c.db.QueryContext(ctx, statement)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error listing databases: %v", err)), nil
	}
	defer rows.Close()

	return finishRows(rows, op), nil
}

func (c *ClickHouse) handleListTables(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	database := req.GetString("database", "")

	var query string
	if database != "" {
		if strings.ContainsAny(database, "`;'\"\\") {
			return mcp.NewToolResultError("invalid database name"), nil
		}
		query = fmt.Sprintf(
			"SELECT database, name, engine, total_rows, total_bytes FROM system.tables WHERE database = '%s' ORDER BY name",
			database,
		)
	} else {
		query = "SELECT database, name, engine, total_rows, total_bytes FROM system.tables WHERE database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema') ORDER BY database, name"
	}

	ctx, op := c.startStatement(ctx, database, query)
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error listing tables: %v", err)), nil
	}
	defer rows.Close()

	return finishRows(rows, op), nil
}

func (c *ClickHouse) handleDescribeTable(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	table, err := req.RequireString("table")
	if err != nil {
		return mcp.NewToolResultError("table parameter is required"), nil
	}

	if strings.ContainsAny(table, "`;'\"\\") {
		return mcp.NewToolResultError("invalid table name"), nil
	}

	database := c.defaultDatabase
	tableName := table
	if parts := strings.SplitN(table, ".", 2); len(parts) == 2 {
		database = parts[0]
		tableName = parts[1]
	}

	if database == "" {
		return mcp.NewToolResultError("no database specified — use 'database.table' notation or set a default database in config"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	query := fmt.Sprintf(
		"SELECT name, type, default_kind, default_expression, comment FROM system.columns WHERE database = '%s' AND table = '%s' ORDER BY position",
		database, tableName,
	)

	ctx, op := c.startStatement(ctx, database, query)
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error describing table: %v", err)), nil
	}
	defer rows.Close()

	results, err := readRows(rows)
	op.RowsReturned(int64(len(results)))
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(err.Error()), nil
	}
	if len(results) == 0 {
		op.End(nil)
		return mcp.NewToolResultError(fmt.Sprintf("table '%s' not found", table)), nil
	}
	op.End(nil)

	data, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("result cannot be written as JSON: %v", err)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

func (c *ClickHouse) Close() error {
	return c.db.Close()
}

// insertBehindWith reports whether a statement begins with WITH and holds
// the word INSERT anywhere. ClickHouse has no read-only transaction to run a
// query in, and it takes a WITH clause in front of an INSERT: the first word
// alone would let a write through as a read. The whole text is searched —
// also its comments and its literals, as for OUTFILE on MariaDB — because
// where the server sees a comment is the server's to say.
func insertBehindWith(statement string) bool {
	// The first word as isReadQuery reads it: whatever that takes for
	// blank in front of the statement is blank here too.
	first := strings.ToUpper(strings.TrimSpace(statement))
	return strings.HasPrefix(first, "WITH") && insertWord.MatchString(statement)
}

var insertWord = regexp.MustCompile(`(?i)\binsert\b`)
