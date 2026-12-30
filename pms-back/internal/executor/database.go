package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"pms/internal/domain"
	"pms/internal/mapping"
)

// ConnectionProvider resolves named connections configured in the UI.
type ConnectionProvider interface {
	GetConnectionByName(ctx context.Context, name string) (*domain.Connection, error)
}

type DatabaseConfig struct {
	Connection string `json:"connection"`
	// query (returns rows) | exec (insert/update/delete, returns rows_affected)
	Mode string `json:"mode"`
	// SQL text. {{placeholders}} are NEVER interpolated: each one becomes a
	// bound parameter ($1, $2 ... or ? for MySQL), preventing SQL injection.
	SQL string `json:"sql"`
	// Optional explicit positional parameters for SQL written with $1/$2.
	Params      []mapping.KV `json:"params"`
	MaxRows     int          `json:"max_rows"`
	FailIfEmpty bool         `json:"fail_if_empty"`
}

type DatabaseExecutor struct {
	deps  *Deps
	mu    sync.Mutex
	pools map[string]*pooled
}

type pooled struct {
	db  *sql.DB
	dsn string
}

func (e *DatabaseExecutor) Type() string { return domain.StageDatabase }
func (e *DatabaseExecutor) Describe() TypeInfo {
	return TypeInfo{Type: domain.StageDatabase, Label: "Database Query", Description: "Run a parameterized SQL query against a configured connection",
		Outcomes: []string{domain.OutcomeSuccess, domain.OutcomeFailure, "empty"}}
}

var sqlPlaceholderRe = regexp.MustCompile(`\{\{\s*(.*?)\s*\}\}`)

// BuildSQL converts {{expr}} placeholders into positional parameters.
func BuildSQL(r *mapping.Resolver, driver, text string, explicit []mapping.KV) (string, []any) {
	var args []any
	n := 0
	q := sqlPlaceholderRe.ReplaceAllStringFunc(text, func(m string) string {
		expr := sqlPlaceholderRe.FindStringSubmatch(m)[1]
		v, _ := r.Eval(expr)
		args = append(args, sqlArg(v))
		n++
		if driver == "mysql" {
			return "?"
		}
		return "$" + strconv.Itoa(n)
	})
	if n == 0 {
		for _, p := range explicit {
			if !p.IsEnabled() {
				continue
			}
			args = append(args, sqlArg(r.ResolveSource(p.Value)))
		}
	}
	return q, args
}

func sqlArg(v any) any {
	switch t := v.(type) {
	case map[string]any, []any:
		b, _ := json.Marshal(t)
		return string(b)
	case float64:
		if t == float64(int64(t)) {
			return int64(t)
		}
	}
	return v
}

func (e *DatabaseExecutor) Execute(ctx context.Context, req *Request) *Result {
	var cfg DatabaseConfig
	if err := decodeConfig(req.Stage, &cfg); err != nil {
		return failed(err, false)
	}
	if strings.TrimSpace(cfg.SQL) == "" {
		return failed(errors.New("sql is required"), false)
	}
	conn, err := e.connection(ctx, cfg.Connection)
	if err != nil {
		return failed(err, false)
	}
	r := mapping.NewResolver(req.Ctx)
	if err := e.guardInternal(conn, cfg.SQL); err != nil {
		return failed(err, false)
	}
	query, args := BuildSQL(r, conn.Driver, cfg.SQL, cfg.Params)
	mode := strings.ToLower(cfg.Mode)
	if mode == "" {
		mode = "query"
	}
	res := &Result{Request: map[string]any{"connection": conn.Name, "driver": conn.Driver, "mode": mode, "sql": query, "params": args}, Missing: r.Missing}

	if req.MockResponse != nil {
		res.Status, res.Response, res.Meta = StatusCompleted, normalizeRowsMock(req.MockResponse), map[string]any{"mocked": true}
		return res
	}
	if req.DryRun {
		res.Status, res.Meta = StatusCompleted, map[string]any{"dry_run": true}
		return res
	}
	if conn.ReadOnly && mode == "exec" {
		return &Result{Status: StatusFailed, Error: "connection " + conn.Name + " is read-only", Request: res.Request}
	}
	db, err := e.pool(conn)
	if err != nil {
		res.Status, res.Error, res.Retryable = StatusFailed, err.Error(), true
		return res
	}
	start := time.Now()
	if mode == "exec" {
		out, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			res.Status, res.Error, res.Retryable = StatusFailed, err.Error(), isTransientDBErr(err)
			return res
		}
		n, _ := out.RowsAffected()
		res.Response = map[string]any{"rows_affected": float64(n)}
		res.Meta = map[string]any{"duration_ms": time.Since(start).Milliseconds()}
		res.Status, res.Outcome = StatusCompleted, domain.OutcomeSuccess
		return res
	}

	maxRows := cfg.MaxRows
	if maxRows <= 0 {
		maxRows = 1000
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		res.Status, res.Error, res.Retryable = StatusFailed, err.Error(), isTransientDBErr(err)
		return res
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	numeric := map[int]bool{}
	if types, err := rows.ColumnTypes(); err == nil {
		for i, t := range types {
			switch strings.ToUpper(t.DatabaseTypeName()) {
			case "NUMERIC", "DECIMAL", "NEWDECIMAL", "MONEY":
				numeric[i] = true
			}
		}
	}
	list := []any{}
	for rows.Next() && len(list) < maxRows {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			res.Status, res.Error = StatusFailed, err.Error()
			return res
		}
		row := map[string]any{}
		for i, c := range cols {
			v := dbValue(vals[i])
			if numeric[i] {
				if str, ok := v.(string); ok {
					if f, err := strconv.ParseFloat(str, 64); err == nil {
						v = f
					}
				}
			}
			row[c] = v
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		return res
	}
	var first any = map[string]any{}
	if len(list) > 0 {
		first = list[0]
	}
	colsAny := make([]any, len(cols))
	for i, c := range cols {
		colsAny[i] = c
	}
	res.Response = map[string]any{"rows": list, "row_count": float64(len(list)), "first": first, "columns": colsAny}
	res.Meta = map[string]any{"duration_ms": time.Since(start).Milliseconds()}
	res.Status, res.Outcome = StatusCompleted, domain.OutcomeSuccess
	if len(list) == 0 {
		res.Outcome = "empty"
		if cfg.FailIfEmpty {
			res.Status, res.Outcome, res.Error = StatusFailed, domain.OutcomeFailure, "query returned no rows"
		}
	}
	return res
}

// normalizeRowsMock lets users paste either a list of rows or the full shape.
func normalizeRowsMock(v any) any {
	if arr, ok := v.([]any); ok {
		var first any = map[string]any{}
		if len(arr) > 0 {
			first = arr[0]
		}
		return map[string]any{"rows": arr, "row_count": float64(len(arr)), "first": first}
	}
	return v
}

func dbValue(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case []byte:
		var j any
		if json.Unmarshal(t, &j) == nil {
			return j
		}
		return string(t)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	case int64:
		return float64(t)
	case int32:
		return float64(t)
	case int:
		return float64(t)
	case float32:
		return float64(t)
	case bool, string, float64:
		return t
	case [16]byte: // uuid
		return fmt.Sprintf("%x-%x-%x-%x-%x", t[0:4], t[4:6], t[6:8], t[8:10], t[10:16])
	default:
		return mapping.Normalize(t)
	}
}

func isTransientDBErr(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "connection") || strings.Contains(s, "timeout") || strings.Contains(s, "deadlock")
}

func (e *DatabaseExecutor) connection(ctx context.Context, name string) (*domain.Connection, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("connection is required")
	}
	if e.deps.Connections == nil {
		return nil, errors.New("no connection provider configured")
	}
	c, err := e.deps.Connections.GetConnectionByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("connection %q: %w", name, err)
	}
	return c, nil
}

func (e *DatabaseExecutor) pool(c *domain.Connection) (*sql.DB, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.pools[c.Name]; ok {
		if p.dsn == c.DSN {
			return p.db, nil
		}
		_ = p.db.Close() // DSN edited in the UI: rebuild
		delete(e.pools, c.Name)
	}
	driver := "pgx"
	if c.Driver == "mysql" {
		driver = "mysql"
	}
	db, err := sql.Open(driver, c.DSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(5)
	db.SetConnMaxIdleTime(5 * time.Minute)
	e.pools[c.Name] = &pooled{db: db, dsn: c.DSN}
	return db, nil
}

// TestConnection pings a connection (used by the connections UI).
func TestConnection(ctx context.Context, c *domain.Connection) error {
	driver := "pgx"
	if c.Driver == "mysql" {
		driver = "mysql"
	}
	db, err := sql.Open(driver, c.DSN)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.PingContext(ctx)
}

// guardInternal enforces ALLOW_INTERNAL_SQL=false: a database stage whose
// connection points at the engine's own database may not reach the engine
// schema (by name in the SQL, through its search_path, or by changing the
// search_path). Mock and lookup schemas in the same database stay usable.
// A database role with grants only on its own schema is the stronger fix.
func (e *DatabaseExecutor) guardInternal(c *domain.Connection, sql string) error {
	g := e.deps.EngineDB
	if e.deps.AllowInternal || g == nil || c.Driver == "mysql" {
		return nil
	}
	cc, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil // the connection fails later with its own error
	}
	if !strings.EqualFold(cc.Host, g.Host) || cc.Port != g.Port || cc.Database != g.Database {
		return nil
	}
	refusal := fmt.Errorf("connection %q points at the engine's own database; access to schema %q is refused (ALLOW_INTERNAL_SQL=false)", c.Name, g.Schema)
	for _, p := range strings.Split(cc.RuntimeParams["search_path"], ",") {
		if strings.EqualFold(strings.Trim(strings.TrimSpace(p), `"`), g.Schema) {
			return refusal
		}
	}
	if internalSchemaRef(g.Schema).MatchString(sql) || searchPathRe.MatchString(sql) {
		return refusal
	}
	return nil
}

var searchPathRe = regexp.MustCompile(`(?i)\bsearch_path\b|\bset_config\s*\(`)

func internalSchemaRef(schema string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^a-z0-9_])"?` + regexp.QuoteMeta(schema) + `"?\s*\.`)
}
