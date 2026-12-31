package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

type PostgreSQL struct {
	db *sql.DB

	// What the statements of this connection are recorded under.
	database string
	host     string
	port     int
}

func NewPostgreSQL(conn config.Connection, dialer Dialer) (*PostgreSQL, error) {
	// Built as a URL, part by part: a database name with "?" or "&" in it
	// stays a name and cannot add options to the connection.
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(conn.User, conn.Password),
		Host:     net.JoinHostPort(bareHost(conn.Host), strconv.Itoa(conn.Port)),
		Path:     "/" + conn.Database,
		RawQuery: "sslmode=disable&connect_timeout=10",
	}

	connector, err := pq.NewConnector(dsn.String())
	if err != nil {
		// The error of a URL that does not parse quotes the URL, and the
		// URL holds the password.
		var parse *url.Error
		if errors.As(err, &parse) {
			err = parse.Err
		}
		return nil, fmt.Errorf("open postgresql: %w", err)
	}

	if dialer != nil {
		connector.Dialer(&pqDialerAdapter{dialer: dialer})
	}

	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &PostgreSQL{db: db, database: conn.Database, host: conn.Host, port: conn.Port}, nil
}

// startStatement opens the operation of one statement.
func (p *PostgreSQL) startStatement(ctx context.Context, statement string) (context.Context, *telemetry.Operation) {
	return telemetry.StartDB(ctx, telemetry.DBPostgreSQL, p.database, p.host, p.port, statement)
}

// NewPQDialerAdapter creates a pq.Dialer that routes through the given Dialer.
func NewPQDialerAdapter(d Dialer) *pqDialerAdapter {
	return &pqDialerAdapter{dialer: d}
}

// pqDialerAdapter adapts our Dialer interface to pq.Dialer.
type pqDialerAdapter struct {
	dialer Dialer
}

func (d *pqDialerAdapter) Dial(network, address string) (net.Conn, error) {
	return d.dialer.DialContext(context.Background(), network, address)
}

func (d *pqDialerAdapter) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.dialer.DialContext(ctx, network, address)
}

func (p *PostgreSQL) Tools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("query",
				mcp.WithDescription("Execute a read-only SQL query against PostgreSQL and return results as JSON. Use for SELECT, SHOW, EXPLAIN."),
				mcp.WithString("query", mcp.Required(), mcp.Description("SQL SELECT query to execute")),
			),
			Handler: p.handleQuery,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_tables",
				mcp.WithDescription("List all tables in the configured PostgreSQL database."),
			),
			Handler: p.handleListTables,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("describe_table",
				mcp.WithDescription("Show the schema of a PostgreSQL table including columns, types, nullability, and defaults."),
				mcp.WithString("table", mcp.Required(), mcp.Description("Table name to describe")),
			),
			Handler: p.handleDescribeTable,
			Access:  AccessRead,
		},
	}
}

func (p *PostgreSQL) handleQuery(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError("query parameter is required"), nil
	}

	if !isReadQuery(query) {
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "only SELECT/SHOW/EXPLAIN/WITH queries allowed"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	ctx, op := p.startStatement(ctx, query)
	rows, done, err := queryReadOnly(ctx, p.db, query, true)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("query error: %v", err)), nil
	}
	defer done()

	return finishRows(rows, op), nil
}

func (p *PostgreSQL) handleListTables(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	const statement = `
		SELECT table_schema || '.' || table_name AS table_name
		FROM information_schema.tables
		WHERE table_schema NOT IN ('pg_catalog', 'information_schema')
		ORDER BY table_schema, table_name`
	ctx, op := p.startStatement(ctx, statement)
	rows, err := p.db.QueryContext(ctx, statement)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error listing tables: %v", err)), nil
	}
	defer rows.Close()

	return finishNames(rows, op), nil
}

func (p *PostgreSQL) handleDescribeTable(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	table, err := req.RequireString("table")
	if err != nil {
		return mcp.NewToolResultError("table parameter is required"), nil
	}

	if strings.ContainsAny(table, "`;'\"\\") {
		return mcp.NewToolResultError("invalid table name"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	schema := "public"
	tableName := table
	if parts := strings.SplitN(table, ".", 2); len(parts) == 2 {
		schema = parts[0]
		tableName = parts[1]
	}

	const statement = `
		SELECT column_name, data_type, is_nullable, column_default
		FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2
		ORDER BY ordinal_position`
	ctx, op := p.startStatement(ctx, statement)
	rows, err := p.db.QueryContext(ctx, statement, schema, tableName)
	if err != nil {
		op.End(err)
		return mcp.NewToolResultError(fmt.Sprintf("error describing table: %v", err)), nil
	}
	defer rows.Close()

	return finishRows(rows, op), nil
}

func (p *PostgreSQL) Close() error {
	return p.db.Close()
}
