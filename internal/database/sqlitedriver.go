// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Wraps the modernc.org/sqlite driver to rewrite the Postgres spellings the queries use into SQLite forms, so every query is written once

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
)

const sqliteDriverName = "sqlite-matinee"
const sqliteTimeLayout = "2006-01-02 15:04:05.000"
const sqliteNow = "strftime('%Y-%m-%d %H:%M:%f','now')"

// SQLite reads the path as a URI, so a question mark or hash in the data directory must be escaped
func sqliteDSN(path string) string {
	return "file:" + sqliteURIPath(path) +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-64000)" +
		fmt.Sprintf("&_pragma=mmap_size(%d)", sqliteMmapBytes()) +
		"&_texttotime=1" +
		"&_txlock=immediate"
}

// Mapped pages are read without the page cache lock, which every connection of this SQLite build shares. Windows and 32-bit hosts keep plain reads
func sqliteMmapBytes() int64 {
	if runtime.GOOS == "windows" || strconv.IntSize < 64 {
		return 0
	}
	return 1 << 31
}

func sqliteURIPath(path string) string {
	escaped := strings.ReplaceAll(path, "%", "%25")
	escaped = strings.ReplaceAll(escaped, "?", "%3f")
	return strings.ReplaceAll(escaped, "#", "%23")
}

func init() {
	registerSQLiteFunctions()
	probe, err := sql.Open("sqlite", "")
	if err != nil {
		panic(fmt.Sprintf("sqlite driver unavailable: %v", err))
	}
	inner := probe.Driver()
	probe.Close()
	sql.Register(sqliteDriverName, rewriteDriver{inner: inner})
}

var (
	_ driver.Driver             = rewriteDriver{}
	_ driver.Conn               = (*rewriteConn)(nil)
	_ driver.ConnBeginTx        = (*rewriteConn)(nil)
	_ driver.ConnPrepareContext = (*rewriteConn)(nil)
	_ driver.ExecerContext      = (*rewriteConn)(nil)
	_ driver.QueryerContext     = (*rewriteConn)(nil)
	_ driver.NamedValueChecker  = (*rewriteConn)(nil)
	_ driver.Stmt               = (*rewriteStmt)(nil)
	_ driver.StmtExecContext    = (*rewriteStmt)(nil)
	_ driver.StmtQueryContext   = (*rewriteStmt)(nil)
	_ driver.NamedValueChecker  = (*rewriteStmt)(nil)
)

type rewriteDriver struct {
	inner driver.Driver
}

func (d rewriteDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &rewriteConn{inner: c}, nil
}

type rewriteConn struct {
	inner driver.Conn
}

func (c *rewriteConn) Prepare(query string) (driver.Stmt, error) {
	s, err := c.inner.Prepare(rewriteSQLite(query))
	if err != nil {
		return nil, err
	}
	return &rewriteStmt{inner: s}, nil
}

func (c *rewriteConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	query = rewriteSQLite(query)
	if p, ok := c.inner.(driver.ConnPrepareContext); ok {
		s, err := p.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &rewriteStmt{inner: s}, nil
	}
	s, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &rewriteStmt{inner: s}, nil
}

func (c *rewriteConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(ctx, rewriteSQLite(query), args)
}

func (c *rewriteConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.QueryContext(ctx, rewriteSQLite(query), args)
}

func (c *rewriteConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *rewriteConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.inner.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("the wrapped SQLite driver does not implement driver.ConnBeginTx")
	}
	return b.BeginTx(ctx, opts)
}

func (c *rewriteConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *rewriteConn) Close() error {
	return c.inner.Close()
}

func (c *rewriteConn) CheckNamedValue(nv *driver.NamedValue) error {
	return checkSQLiteValue(nv)
}

type rewriteStmt struct {
	inner driver.Stmt
}

func (s *rewriteStmt) Close() error  { return s.inner.Close() }
func (s *rewriteStmt) NumInput() int { return s.inner.NumInput() }
func (s *rewriteStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), namedValues(args))
}

func (s *rewriteStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), namedValues(args))
}

// Ordinals are 1-based, the numbering the placeholders already use
func namedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return named
}

func (s *rewriteStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := s.inner.(driver.StmtExecContext); ok {
		return e.ExecContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (s *rewriteStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := s.inner.(driver.StmtQueryContext); ok {
		return q.QueryContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (s *rewriteStmt) CheckNamedValue(nv *driver.NamedValue) error {
	return checkSQLiteValue(nv)
}

// Binds timestamps as sortable UTC text after the default conversion, which unwraps pointers and sql.NullTime
func checkSQLiteValue(nv *driver.NamedValue) error {
	value, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	if t, ok := value.(time.Time); ok {
		value = t.UTC().Format(sqliteTimeLayout)
	}
	nv.Value = value
	return nil
}

var (
	rewriteCache  sync.Map
	intervalRe    = regexp.MustCompile(`NOW\(\)\s*([+-])\s*INTERVAL\s*'([^']*)'`)
	placeholderRe = regexp.MustCompile(`\$(\d+)`)
)

func rewriteSQLite(query string) string {
	if cached, ok := rewriteCache.Load(query); ok {
		return cached.(string)
	}
	out := intervalRe.ReplaceAllStringFunc(query, func(m string) string {
		sub := intervalRe.FindStringSubmatch(m)
		sign, body := sub[1], sub[2]
		fields := strings.Fields(body)
		var mods strings.Builder
		if len(fields) >= 2 && len(fields)%2 == 0 {
			for i := 0; i < len(fields); i += 2 {
				fmt.Fprintf(&mods, ",'%s%s %s'", sign, fields[i], fields[i+1])
			}
		} else {
			fmt.Fprintf(&mods, ",'%s%s'", sign, body)
		}
		return "strftime('%Y-%m-%d %H:%M:%f','now'" + mods.String() + ")"
	})
	out = strings.ReplaceAll(out, "NOW()", sqliteNow)
	out = strings.ReplaceAll(out, "CURRENT_TIMESTAMP", sqliteNow)
	out = placeholderRe.ReplaceAllString(out, "?$1")
	out = strings.ReplaceAll(out, "GREATEST(", "max(")
	out = strings.ReplaceAll(out, "LEAST(", "min(")
	rewriteCache.Store(query, out)
	return out
}

var (
	registerOnce sync.Once
	regexpCache  sync.Map
)

func registerSQLiteFunctions() {
	registerOnce.Do(func() {
		mustRegister("matinee_search_key", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			value, _ := args[0].(string)
			return SearchKey(value), nil
		})
		mustRegister("ufold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			s, ok := args[0].(string)
			if !ok {
				return args[0], nil
			}
			return strings.ToLower(s), nil
		})
		mustRegister("regexp_replace", -1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			return sqliteRegexpReplace(args)
		})
	})
}

func mustRegister(name string, nArg int, fn func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error)) {
	if err := sqlite.RegisterDeterministicScalarFunction(name, int32(nArg), fn); err != nil {
		panic(fmt.Sprintf("failed to register sqlite function %s: %v", name, err))
	}
}

func sqliteRegexpReplace(args []driver.Value) (driver.Value, error) {
	strArg := func(i int) (string, bool) {
		if i >= len(args) || args[i] == nil {
			return "", false
		}
		s, ok := args[i].(string)
		return s, ok
	}
	src, okSrc := strArg(0)
	pattern, okPat := strArg(1)
	replacement, okRep := strArg(2)
	if !okSrc || !okPat || !okRep {
		return nil, nil
	}
	flags := ""
	if len(args) == 4 {
		flags, _ = strArg(3)
	}

	key := flags + "\x00" + pattern + "\x00" + replacement
	var rep *compiledReplace
	if cached, ok := regexpCache.Load(key); ok {
		rep = cached.(*compiledReplace)
	} else {
		goPattern := pattern
		if strings.Contains(flags, "i") {
			goPattern = "(?i)" + goPattern
		}
		compiled, err := regexp.Compile(goPattern)
		if err != nil {
			return nil, fmt.Errorf("regexp_replace: %w", err)
		}
		rep = &compiledReplace{re: compiled, template: backrefRe.ReplaceAllString(replacement, "${$1}")}
		regexpCache.Store(key, rep)
	}

	if strings.Contains(flags, "g") {
		return rep.re.ReplaceAllString(src, rep.template), nil
	}
	loc := rep.re.FindStringSubmatchIndex(src)
	if loc == nil {
		return src, nil
	}
	expanded := rep.re.ExpandString(nil, rep.template, src, loc)
	return src[:loc[0]] + string(expanded) + src[loc[1]:], nil
}

// Replacement already rewritten from \N to Go's ${N} form, so a query that repeats the call per row converts neither again
type compiledReplace struct {
	re       *regexp.Regexp
	template string
}

var backrefRe = regexp.MustCompile(`\\(\d)`)
