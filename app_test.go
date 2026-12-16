package main

// Integration tests against the throwaway cluster from scripts/devdb.sh
// (127.0.0.1:55432, fixture/fixture.sql). Skipped if it isn't running.

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/zalando/go-keyring"
)

const devPort = 55432

func init() {
	appName = "open-tableplus-test" // don't count a dev server running alongside
	keyring.MockInit()              // never touch the real keychain
}

type env struct {
	t     *testing.T
	url   string
	token string
	conn  string // id of the fixture connection
	db    string // the database the sql and export helpers use
	dir   string // config dir
}

func setup(t *testing.T) *env {
	t.Helper()
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", devPort), time.Second); err != nil {
		t.Skip("devdb not running: scripts/devdb.sh start")
	} else {
		c.Close()
	}
	e := serve(t)
	var c ConnView
	e.must("PUT", "/api/conns", Conn{Name: "fixture", Host: "127.0.0.1", Port: devPort, User: "postgres", Database: "fixture_a", SSLMode: "disable"}, &c)
	e.conn, e.db = c.ID, "fixture_a"
	return e
}

// serve starts the app on a fresh config dir, with no connections.
func serve(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	token, err := loadToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(store)
	srv := httptest.NewUnstartedServer(nil)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	srv.Config.Handler = guard(port, token, app.routes())
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		for _, p := range app.pools.m {
			p.Close()
		}
	})

	return &env{t: t, url: srv.URL, token: token, dir: dir}
}

// call does an authenticated request and returns status and body.
func (e *env) call(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, e.url+path, rd)
	req.AddCookie(&http.Cookie{Name: "open_tableplus", Value: e.token})
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, nil
}

func (e *env) must(method, path string, body, out any) {
	e.t.Helper()
	status, b, err := e.call(context.Background(), method, path, body)
	if err != nil || status != 200 {
		e.t.Fatalf("%s %s: %d %s %v", method, path, status, b, err)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) rows(db string, req RowsReq) Result {
	e.t.Helper()
	var r Result
	e.must("POST", "/api/c/"+e.conn+"/"+db+"/rows", req, &r)
	return r
}

func (e *env) sql(sql string) (int, Result, apiError) {
	e.t.Helper()
	status, b, err := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/"+e.db+"/sql", map[string]string{"sql": sql})
	if err != nil {
		e.t.Fatal(err)
	}
	var r Result
	var ae apiError
	json.Unmarshal(b, &r)
	json.Unmarshal(b, &ae)
	return status, r, ae
}

func ids(r Result) string {
	var out []string
	for _, row := range r.Rows {
		out = append(out, *row[0])
	}
	return strings.Join(out, ",")
}

func cell(r Result, row int, col string) *string {
	for i, c := range r.Columns {
		if c.Name == col {
			return r.Rows[row][i]
		}
	}
	panic("no column " + col)
}

func psql(t *testing.T, db, sql string) string {
	t.Helper()
	cmd := exec.Command("psql", "-h", "127.0.0.1", "-p", fmt.Sprint(devPort), "-U", "postgres", "-d", db, "-XqAt", "-v", "ON_ERROR_STOP=1")
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestExactValues(t *testing.T) {
	e := setup(t)
	r := e.rows("fixture_a", RowsReq{Schema: "app", Table: "users"})
	if len(r.Rows) != 4 || ids(r) != "1,2,3,4" {
		t.Fatalf("rows: %s", ids(r))
	}
	// Compare every cell with psql's text output, column by column.
	for _, col := range r.Columns {
		want := strings.ReplaceAll(psql(t, "fixture_a", fmt.Sprintf(`\pset null <NULL>
SELECT %s FROM app.users ORDER BY id`, ident(col.Name))), "\n", "|")
		var got []string
		for i := range r.Rows {
			if v := cell(r, i, col.Name); v == nil {
				got = append(got, "<NULL>")
			} else {
				got = append(got, *v)
			}
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%s: got %q want %q", col.Name, strings.Join(got, "|"), want)
		}
	}
	if cell(r, 0, "nickname") != nil || cell(r, 1, "nickname") == nil || *cell(r, 1, "nickname") != "" {
		t.Error("NULL and empty string must stay distinct")
	}
	if *cell(r, 0, "big") != "9223372036854775807" || *cell(r, 0, "balance") != "12345678901234567890.1234567890" {
		t.Error("int8/numeric not exact")
	}
	if !r.Columns[0].PK || r.Columns[0].Type != "bigint" || r.Columns[3].Type != "numeric(38,10)" {
		t.Errorf("column metadata: %+v", r.Columns)
	}
}

func TestSearchAndFilters(t *testing.T) {
	e := setup(t)
	u := func(req RowsReq) string { req.Schema, req.Table = "app", "users"; return ids(e.rows("fixture_a", req)) }
	cases := []struct {
		name string
		req  RowsReq
		want string
	}{
		{"quick search literal %", RowsReq{Q: "100%"}, "4"},
		{"quick search literal _", RowsReq{Q: "_real_"}, "4"},
		{"quick search any column", RowsReq{Q: "DEADBEEF"}, "1"},
		{"quick search case-insensitive", RowsReq{Q: "BOB@"}, "2"},
		{"bigint >", RowsReq{Filters: []Filter{{"big", ">", "0"}}}, "1,4"},
		{"numeric =", RowsReq{Filters: []Filter{{"balance", "=", "-0.0000000001"}}}, "3"},
		{"is null", RowsReq{Filters: []Filter{{"nickname", "is null", ""}}}, "1"},
		{"is not null AND contains", RowsReq{Filters: []Filter{{"nickname", "is not null", ""}, {"email", "contains", "dee"}}}, "4"},
		{"timestamptz <", RowsReq{Filters: []Filter{{"created_at", "<", "2000-01-01T00:00:00Z"}}}, "2"},
		{"bool =", RowsReq{Filters: []Filter{{"active", "=", "true"}}}, "1,4"},
		{"sort desc nulls last", RowsReq{Sort: "nickname", Desc: true}, "4,3,2,1"},
	}
	for _, c := range cases {
		if got := u(c.req); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	// Empty results are [] not null, for both endpoints.
	_, b, _ := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/rows",
		RowsReq{Schema: "app", Table: "users", Filters: []Filter{{"email", "contains", "no-such-email"}}})
	if !strings.Contains(string(b), `"rows":[]`) {
		t.Errorf("empty filter result: %s", b)
	}
	for _, q := range []string{"SELECT 1 WHERE false", "SET search_path = public"} {
		_, b, _ = e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/sql", map[string]string{"sql": q})
		if !strings.Contains(string(b), `"rows":[]`) || strings.Contains(string(b), `"columns":null`) {
			t.Errorf("%s: %s", q, b)
		}
	}

	// Hostile identifiers are rejected, not interpolated.
	status, _, _ := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/rows",
		RowsReq{Schema: "app", Table: "users", Filters: []Filter{{`id"; DROP TABLE x; --`, "=", "1"}}})
	if status != 400 {
		t.Errorf("bad column: status %d", status)
	}
	status, _, _ = e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/rows",
		RowsReq{Schema: "app", Table: "users", Filters: []Filter{{"id", "= 1 OR 1=1 --", "1"}}})
	if status != 400 {
		t.Errorf("bad op: status %d", status)
	}
	// Bad value is a clean Postgres error, not a crash.
	status, b, _ = e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/rows",
		RowsReq{Schema: "app", Table: "users", Filters: []Filter{{"big", "=", "abc"}}})
	if status != 422 || !strings.Contains(string(b), "invalid input syntax") {
		t.Errorf("bad value: %d %s", status, b)
	}
}

func TestBigTablePaging(t *testing.T) {
	e := setup(t)
	start := time.Now()
	r := e.rows("fixture_a", RowsReq{Schema: "app", Table: "events"})
	if d := time.Since(start); d > time.Second {
		t.Errorf("first page took %v", d)
	}
	if len(r.Rows) != 100 || !r.More || r.Total == nil || *r.Total < 900000 {
		t.Fatalf("page 0: %d rows more=%v total=%v", len(r.Rows), r.More, r.Total)
	}
	p1 := e.rows("fixture_a", RowsReq{Schema: "app", Table: "events", Page: 1})
	if *p1.Rows[0][0] != "101" {
		t.Errorf("page 1 starts at %s", *p1.Rows[0][0])
	}
	// Sorting by a low-cardinality column stays stable across pages (PK tiebreak).
	a := e.rows("fixture_a", RowsReq{Schema: "app", Table: "events", Sort: "kind", Page: 0})
	b := e.rows("fixture_a", RowsReq{Schema: "app", Table: "events", Sort: "kind", Page: 1})
	last, _ := strconv.Atoi(*a.Rows[99][0])
	first, _ := strconv.Atoi(*b.Rows[0][0])
	if *cell(a, 99, "kind") != *cell(b, 0, "kind") || last >= first {
		t.Errorf("unstable paging: %s then %s", *a.Rows[99][0], *b.Rows[0][0])
	}
	// No-PK table and view are browsable.
	if n := len(e.rows("fixture_a", RowsReq{Schema: "public", Table: "logs"}).Rows); n != 4 {
		t.Errorf("logs: %d", n)
	}
	if v := e.rows("fixture_a", RowsReq{Schema: "app", Table: "active_users"}); len(v.Rows) != 2 || v.Total != nil {
		t.Errorf("view: %d rows total=%v", len(v.Rows), v.Total)
	}
}

func TestSQL(t *testing.T) {
	e := setup(t)
	status, r, _ := e.sql("SELECT * FROM app.events;")
	if status != 200 || len(r.Rows) != 500 || !r.More || r.Columns[4].Type != "timestamp with time zone" {
		t.Fatalf("big select: %d rows=%d more=%v", status, len(r.Rows), r.More)
	}
	if _, r, _ := e.sql("SELECT kind, count(*) AS n FROM app.events GROUP BY 1 ORDER BY 1"); len(r.Columns) != 2 ||
		r.Columns[0].Name != "kind" || r.Columns[0].Type != "text" || r.Columns[1].Name != "n" || r.Columns[1].Type != "bigint" {
		t.Errorf("column names/types: %+v", r.Columns)
	}
	if status, r, _ := e.sql("SHOW server_version"); status != 200 || len(r.Rows) != 1 || r.Columns[0].Name != "server_version" {
		t.Errorf("SHOW: %d %+v", status, r)
	}
	if status, r, _ := e.sql("EXPLAIN SELECT 1"); status != 200 || len(r.Rows) == 0 {
		t.Errorf("EXPLAIN: %d", status)
	}
	if status, r, _ := e.sql("SELECT 12345678901234567890.123::numeric AS n, NULL AS z, '' AS e"); status != 200 ||
		*r.Rows[0][0] != "12345678901234567890.123" || r.Rows[0][1] != nil || *r.Rows[0][2] != "" {
		t.Errorf("values: %d %+v", status, r.Rows)
	}

	// Writes are refused by Postgres, including smuggled multi-statements.
	for _, w := range []string{
		"DELETE FROM public.logs",
		"CREATE TABLE public.x (id int)",
		"SELECT 1; DELETE FROM public.logs",
		"COMMIT; DELETE FROM public.logs",
		"WITH d AS (DELETE FROM public.logs RETURNING *) SELECT * FROM d",
	} {
		if status, _, ae := e.sql(w); status == 200 {
			t.Errorf("write allowed: %q", w)
		} else if ae.Error == "" {
			t.Errorf("%q: empty error", w)
		}
	}
	// Session tricks are undone by the per-request ROLLBACK.
	for i := 0; i < poolMaxConns*2; i++ {
		e.sql("SET default_transaction_read_only = off")
		if status, _, _ := e.sql("DELETE FROM public.logs"); status == 200 {
			t.Fatal("write allowed after SET default_transaction_read_only = off")
		}
	}
	if n := psql(t, "fixture_a", "SELECT count(*) FROM public.logs"); n != "4" {
		t.Fatalf("logs mutated: %s rows", n)
	}

	// Session leftovers that ROLLBACK doesn't undo are reset before reuse.
	for i := 0; i < poolMaxConns*2; i++ {
		e.sql("SELECT pg_advisory_lock(4242)")
		e.sql("PREPARE leftover AS SELECT 1")
	}
	time.Sleep(200 * time.Millisecond)
	if n := psql(t, "fixture_a", "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = 4242"); n != "0" {
		t.Errorf("%s advisory locks left on pooled connections", n)
	}
	if status, _, ae := e.sql("PREPARE leftover AS SELECT 1"); status != 200 {
		t.Errorf("prepared statement leaked across requests: %s", ae.Error)
	}
	if status, r, _ := e.sql("SHOW statement_timeout"); status != 200 || *r.Rows[0][0] != "30s" {
		t.Errorf("statement_timeout lost after DISCARD ALL: %v", r.Rows)
	}

	// Errors carry positions relative to the user's text.
	if _, _, ae := e.sql("SELEC 1"); ae.Code != "42601" || ae.Position != 1 {
		t.Errorf("syntax error: %+v", ae)
	}
	if _, _, ae := e.sql("SELECT * FROM nope"); ae.Code != "42P01" || ae.Position != 15 {
		t.Errorf("missing table: %+v", ae)
	}
	// Big cells are cut and flagged.
	if _, r, _ := e.sql("SELECT body FROM public.blobs"); len(*r.Rows[0][0]) != cellCap || len(r.Cut) != 1 {
		t.Errorf("cut: len=%d cut=%v", len(*r.Rows[0][0]), r.Cut)
	}
}

func TestMultipleDatabases(t *testing.T) {
	e := setup(t)
	var dbs []string
	e.must("GET", "/api/c/"+e.conn+"/dbs", nil, &dbs)
	if !strings.Contains(strings.Join(dbs, ","), "fixture_a,fixture_b") {
		t.Fatalf("dbs: %v", dbs)
	}
	if got := ids(e.rows("fixture_b", RowsReq{Schema: "public", Table: "orders"})); got != "1,2,3" {
		t.Errorf("fixture_b: %s", got)
	}
	var tree []Relation
	e.must("GET", "/api/c/"+e.conn+"/fixture_a/tree", nil, &tree)
	if len(tree) != 5 {
		t.Errorf("tree: %+v", tree)
	}

	// A blackholed host: its requests time out; the good connection keeps answering meanwhile.
	var dead ConnView
	e.must("PUT", "/api/conns", Conn{Name: "dead", Host: "10.255.255.1", Port: 5432, User: "x", Database: "x", SSLMode: "disable"}, &dead)
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		status, _, _ := e.call(context.Background(), "GET", "/api/c/"+dead.ID+"/dbs", nil)
		if status == 200 {
			t.Error("dead host answered")
		}
		done <- time.Since(start)
	}()
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 5; i++ {
		start := time.Now()
		e.rows("fixture_a", RowsReq{Schema: "app", Table: "users"})
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("good conn slowed to %v while dead conn pending", d)
		}
	}
	if d := <-done; d > 7*time.Second {
		t.Errorf("dead conn took %v to fail", d)
	}
}

func TestCancelAndNoLeaks(t *testing.T) {
	e := setup(t)
	backends := func(q string) string {
		return psql(t, "fixture_a", "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'open-tableplus-test'"+q)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	e.call(ctx, "POST", "/api/c/"+e.conn+"/fixture_a/sql", map[string]string{"sql": "SELECT pg_sleep(60)"})
	deadline := time.Now().Add(2 * time.Second)
	for backends(" AND query LIKE '%pg_sleep%' AND state = 'active'") != "0" {
		if time.Now().After(deadline) {
			t.Fatal("query still running 2s after client abort")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Repeated abort / error / success cycles leave at most poolMaxConns sessions.
	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		e.call(ctx, "POST", "/api/c/"+e.conn+"/fixture_a/sql", map[string]string{"sql": "SELECT pg_sleep(1)"})
		cancel()
		e.sql("SELECT * FROM nope")
		e.sql("SELECT 1")
	}
	time.Sleep(500 * time.Millisecond)
	if n := backends(""); n > fmt.Sprint(poolMaxConns) || len(n) > 1 {
		t.Errorf("%s backends after cycles", n)
	}
	if n := backends(" AND state LIKE 'idle in transaction%'"); n != "0" {
		t.Errorf("%s sessions idle in transaction", n)
	}
}

func TestPostgresRestart(t *testing.T) {
	if os.Getenv("SKIP_RESTART") != "" {
		t.Skip()
	}
	e := setup(t)
	e.rows("fixture_a", RowsReq{Schema: "app", Table: "users"}) // warm the pool
	if out, err := exec.Command("scripts/devdb.sh", "restart").CombinedOutput(); err != nil {
		t.Fatalf("restart: %v %s", err, out)
	}
	// The server never needs a restart: within a few tries the pool reconnects.
	var last string
	for i := 0; i < 10; i++ {
		status, b, _ := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/rows", RowsReq{Schema: "app", Table: "users"})
		if status == 200 {
			return
		}
		last = fmt.Sprintf("%d %s", status, b)
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("no recovery after restart: %s", last)
}

func TestSecurity(t *testing.T) {
	e := setup(t)
	do := func(mod func(*http.Request)) int {
		req, _ := http.NewRequest("GET", e.url+"/api/conns", nil)
		mod(req)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	cookie := &http.Cookie{Name: "open_tableplus", Value: e.token}
	if s := do(func(r *http.Request) { r.AddCookie(cookie) }); s != 200 {
		t.Errorf("valid: %d", s)
	}
	if s := do(func(r *http.Request) {}); s != 403 {
		t.Errorf("no cookie: %d", s)
	}
	if s := do(func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "open_tableplus", Value: "nope"}) }); s != 403 {
		t.Errorf("bad cookie: %d", s)
	}
	if s := do(func(r *http.Request) { r.AddCookie(cookie); r.Host = "evil.example:80" }); s != 403 {
		t.Errorf("rebinding host: %d", s)
	}
	if s := do(func(r *http.Request) { r.AddCookie(cookie); r.Header.Set("Origin", "https://evil.example") }); s != 403 {
		t.Errorf("foreign origin: %d", s)
	}
	// Token URL sets the cookie.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(e.url + "/?t=" + e.token)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || len(res.Cookies()) != 1 || !res.Cookies()[0].HttpOnly {
		t.Errorf("token exchange: %d %v", res.StatusCode, res.Cookies())
	}

	// Passwords never come back from the API and the file is 0600.
	var c ConnView
	e.must("PUT", "/api/conns", Conn{Name: "pw", Host: "127.0.0.1", Port: devPort, User: "postgres", Password: "s3cret-pw", Database: "fixture_a"}, &c)
	_, b, _ := e.call(context.Background(), "GET", "/api/conns", nil)
	if strings.Contains(string(b), "s3cret-pw") || !c.HasPassword {
		t.Errorf("password leaked or lost: %s", b)
	}
	// Re-saving without a password keeps the stored one.
	e.must("PUT", "/api/conns", Conn{ID: c.ID, Name: "pw2", Host: "127.0.0.1", Port: devPort, User: "postgres", Database: "fixture_a"}, &c)
	if !c.HasPassword {
		t.Error("password dropped on edit")
	}
}

func TestStoreFileMode(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenStore(dir)
	if _, err := s.Put(Conn{Name: "a", Host: "h", Password: "p"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dir + "/connections.json")
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st.Mode(), err)
	}
	if _, err := s.Put(Conn{Name: "", Host: "h"}); err == nil {
		t.Error("empty name accepted")
	}
}

// export does the browser's form POST and returns status, headers and body.
func (e *env) export(ctx context.Context, req any) (int, http.Header, []byte) {
	e.t.Helper()
	b, _ := json.Marshal(req)
	r, _ := http.NewRequestWithContext(ctx, "POST", e.url+"/api/c/"+e.conn+"/"+e.db+"/export",
		strings.NewReader(url.Values{"req": {string(b)}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: "open_tableplus", Value: e.token})
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, body
}

func TestExport(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// Byte-for-byte the same as Postgres's own CSV (modulo line endings).
	status, h, body := e.export(ctx, RowsReq{Schema: "app", Table: "users"})
	want := psql(t, "fixture_a", `COPY (SELECT * FROM app.users ORDER BY id) TO STDOUT WITH (FORMAT csv, HEADER)`)
	if status != 200 || strings.TrimSpace(strings.ReplaceAll(string(body), "\r\n", "\n")) != want {
		t.Errorf("users csv: %d\n%s\nwant\n%s", status, body, want)
	}
	if !strings.HasPrefix(h.Get("Content-Disposition"), `attachment; filename="users-`) {
		t.Errorf("disposition: %q", h.Get("Content-Disposition"))
	}

	// Filters apply, and there is no 100/500 row cap.
	_, _, body = e.export(ctx, RowsReq{Schema: "app", Table: "events", Filters: []Filter{{"kind", "=", "error"}}})
	recs, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil || len(recs) != 250001 || recs[0][2] != "kind" || recs[1][2] != "error" {
		t.Errorf("filtered export: %d records, err %v", len(recs), err)
	}
	// No 10 KB cell cap.
	_, _, body = e.export(ctx, RowsReq{Schema: "public", Table: "blobs"})
	if recs, _ := csv.NewReader(bytes.NewReader(body)).ReadAll(); len(recs) != 2 || len(recs[1][1]) != 50000 {
		t.Errorf("blob export cut")
	}
	// SQL export; empty result still has a header.
	_, h, body = e.export(ctx, ExportReq{SQL: "SELECT id FROM app.events WHERE id <= 1234;"})
	if n := strings.Count(string(body), "\r\n"); n != 1235 || !strings.Contains(h.Get("Content-Disposition"), "query-") {
		t.Errorf("sql export: %d lines", n)
	}
	if _, _, body = e.export(ctx, ExportReq{SQL: "SELECT 1 AS a WHERE false"}); string(body) != "a\r\n" {
		t.Errorf("empty export: %q", body)
	}
	// Read-only, multi-statement and no-row statements are refused with a JSON error.
	for _, sql := range []string{"DELETE FROM public.logs", "SELECT 1; DELETE FROM public.logs", "SET search_path = public"} {
		if status, h, _ := e.export(ctx, ExportReq{SQL: sql}); status == 200 || h.Get("Content-Type") != "application/json" {
			t.Errorf("%q: %d %s", sql, status, h.Get("Content-Type"))
		}
	}

	// Aborting a download cancels the query in Postgres.
	actx, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	b, _ := json.Marshal(ExportReq{SQL: "SELECT * FROM app.events, generate_series(1, 100)"})
	r, _ := http.NewRequestWithContext(actx, "POST", e.url+"/api/c/"+e.conn+"/fixture_a/export",
		strings.NewReader(url.Values{"req": {string(b)}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: "open_tableplus", Value: e.token})
	if res, err := http.DefaultClient.Do(r); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	deadline := time.Now().Add(3 * time.Second)
	for psql(t, "fixture_a", "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'open-tableplus-test' AND state = 'active' AND query LIKE '%generate_series(1, 100)%'") != "0" {
		if time.Now().After(deadline) {
			t.Fatal("export query still running after the download was aborted")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestStructure(t *testing.T) {
	e := setup(t)
	get := func(table string) map[string]Result {
		var s map[string]Result
		e.must("GET", "/api/c/"+e.conn+"/fixture_a/structure?schema=app&table="+table, nil, &s)
		return s
	}
	users, events := get("users"), get("events")
	cols := users["columns"]
	if len(cols.Rows) != 9 || *cols.Rows[0][0] != "id" || *cols.Rows[0][4] != "yes" || *cols.Rows[3][1] != "numeric(38,10)" ||
		*cols.Rows[1][2] != "not null" || *cols.Rows[5][3] != "true" || cols.Rows[4][3] != nil {
		t.Errorf("users columns: %+v", cols.Rows)
	}
	all := func(r Result) string {
		var out []string
		for _, row := range r.Rows {
			for _, v := range row {
				if v != nil {
					out = append(out, *v)
				}
			}
		}
		return strings.Join(out, " | ")
	}
	if s := all(events["indexes"]); !strings.Contains(s, "events_pkey") || !strings.Contains(s, "(user_id, kind)") {
		t.Errorf("indexes: %s", s)
	}
	if s := all(events["foreignKeys"]); !strings.Contains(s, "events_user_fk") || !strings.Contains(s, "REFERENCES app.users(id)") {
		t.Errorf("foreign keys: %s", s)
	}
	if s := all(users["referencedBy"]); !strings.Contains(s, "app.events") || !strings.Contains(s, "events_user_fk") {
		t.Errorf("referenced by: %s", s)
	}
	if status, _, _ := e.call(context.Background(), "GET", "/api/c/"+e.conn+"/fixture_a/structure?schema=app&table=nope", nil); status == 200 {
		t.Error("missing table answered 200")
	}

	// Environment label round-trips and is validated.
	var c ConnView
	e.must("PUT", "/api/conns", Conn{Name: "p", Host: "h", Env: "prod"}, &c)
	if c.Env != "prod" {
		t.Errorf("env: %+v", c)
	}
	if status, _, _ := e.call(context.Background(), "PUT", "/api/conns", Conn{Name: "p", Host: "h", Env: "live"}); status != 400 {
		t.Errorf("bad env accepted: %d", status)
	}
}

func TestHistory(t *testing.T) {
	e := setup(t)
	hist := func(db string) []HistoryEntry {
		var h []HistoryEntry
		e.must("GET", "/api/c/"+e.conn+"/"+db+"/history", nil, &h)
		return h
	}
	if h := hist("fixture_a"); h == nil || len(h) != 0 {
		t.Fatalf("empty history should be []: %v", h)
	}
	e.sql("SELECT 1")
	e.sql("SELECT * FROM nope")
	e.sql("  SELECT 1  ") // a repeat moves to the top (trimmed)
	h := hist("fixture_a")
	if len(h) != 2 || h[0].SQL != "SELECT 1" || !h[0].OK || h[0].Info[:8] != "SELECT 1" ||
		h[1].SQL != "SELECT * FROM nope" || h[1].OK || h[1].Info != "42P01" || h[0].At < h[1].At {
		t.Errorf("history: %+v", h)
	}

	// A cancelled run isn't recorded.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	e.call(ctx, "POST", "/api/c/"+e.conn+"/fixture_a/sql", map[string]string{"sql": "SELECT pg_sleep(5)"})
	cancel()
	time.Sleep(100 * time.Millisecond)
	if h := hist("fixture_a"); len(h) != 2 {
		t.Errorf("cancelled run recorded: %+v", h[0])
	}

	// Capped at 100, and kept per database.
	for i := 0; i < 120; i++ {
		e.sql(fmt.Sprintf("SELECT %d", i))
	}
	if h := hist("fixture_a"); len(h) != historyCap || h[0].SQL != "SELECT 119" {
		t.Errorf("cap: %d entries, newest %q", len(h), h[0].SQL)
	}
	if h := hist("fixture_b"); len(h) != 0 {
		t.Errorf("fixture_b shares history: %d", len(h))
	}

	// On disk, 0600, and survives a restart; deleting the connection deletes it.
	dir := e.dir
	st, err := os.Stat(dir + "/history.json")
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("history.json: %v %v", st, err)
	}
	reopened, err := OpenStore(dir)
	if err != nil || len(reopened.History(e.conn+"/fixture_a")) != historyCap {
		t.Fatalf("history lost on restart: %v", err)
	}
	e.must("DELETE", "/api/conns/"+e.conn, nil, nil)
	if h := hist("fixture_a"); len(h) != 0 {
		t.Errorf("history kept after deleting the connection: %d", len(h))
	}
	if b, _ := os.ReadFile(dir + "/history.json"); strings.Contains(string(b), e.conn) {
		t.Error("history.json still mentions the deleted connection")
	}
}

func TestEdit(t *testing.T) {
	e := setup(t)
	psql(t, "fixture_b", `TRUNCATE public.notes; INSERT INTO public.notes VALUES (1, 'a', 1, true), (2, 'b', 2, false), (3, 'c', 3, NULL)`)
	psql(t, "fixture_b", `DROP TABLE IF EXISTS public.typed; CREATE TABLE public.typed (id int PRIMARY KEY, c char(5), ip inet); INSERT INTO public.typed VALUES (1, 'ab', '1.2.3.4')`)
	notes := func() string {
		return psql(t, "fixture_b", `SELECT string_agg(concat_ws('|', id, coalesce(body, 'NULL'), coalesce(n::text, 'NULL'), coalesce(done::text, 'NULL'), at::date), ' ' ORDER BY id) FROM public.notes`)
	}
	s := func(v string) *string { return &v }
	edit := func(table string, ch ...Change) (int, string) {
		status, b, err := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_b/edit", EditReq{Schema: "public", Table: table, Changes: ch})
		if err != nil {
			t.Fatal(err)
		}
		return status, string(b)
	}
	before := notes()

	// Off by default.
	if status, b := edit("notes", Change{Op: "delete", Key: map[string]*string{"id": s("1")}}); status != 400 || !strings.Contains(b, "editing is off") {
		t.Fatalf("edit without opt-in: %d %s", status, b)
	}
	var c ConnView
	e.must("PUT", "/api/conns", Conn{ID: e.conn, Name: "fixture", Host: "127.0.0.1", Port: devPort, User: "postgres", Database: "fixture_a", SSLMode: "disable", Editable: true}, &c)
	if !c.Editable {
		t.Fatal("editable not saved")
	}
	// Update (only the chosen row and column), insert with defaults, delete; NULL, '', 0 and false stay distinct.
	status, b := edit("notes",
		Change{Op: "update", Key: map[string]*string{"id": s("1"), "body": s("a")}, Set: map[string]*string{"body": s(""), "n": s("0")}},
		Change{Op: "update", Key: map[string]*string{"id": s("2"), "done": s("f")}, Set: map[string]*string{"body": nil}},
		Change{Op: "insert", Set: map[string]*string{"id": s("4"), "done": s("false")}},
		Change{Op: "delete", Key: map[string]*string{"id": s("3"), "body": s("c"), "n": s("3"), "done": nil}},
	)
	if want := "1||0|true|2026-01-01 2|NULL|2|false|2026-01-01 4|NULL|NULL|false|2026-01-01"; status != 200 || notes() != want {
		t.Fatalf("apply: %d %s\n got %s\nwant %s", status, b, notes(), want)
	}
	before = notes()

	// All or nothing: a bad value in the last change rolls back the first two.
	if status, b := edit("notes",
		Change{Op: "update", Key: map[string]*string{"id": s("1")}, Set: map[string]*string{"body": s("x")}},
		Change{Op: "delete", Key: map[string]*string{"id": s("2")}},
		Change{Op: "update", Key: map[string]*string{"id": s("4")}, Set: map[string]*string{"n": s("not a number")}},
	); status != 422 || notes() != before {
		t.Errorf("partial apply: %d %s %s", status, b, notes())
	}

	// A concurrent change wins: the stale edit matches nothing and nothing is applied.
	psql(t, "fixture_b", `UPDATE public.notes SET body = 'theirs' WHERE id = 1`)
	if status, b := edit("notes",
		Change{Op: "delete", Key: map[string]*string{"id": s("4")}},
		Change{Op: "update", Key: map[string]*string{"id": s("1"), "body": s("")}, Set: map[string]*string{"body": s("mine")}},
	); status != 400 || !strings.Contains(b, "change 2: the row was changed or deleted") ||
		psql(t, "fixture_b", `SELECT body FROM public.notes WHERE id = 1`) != "theirs" || !strings.Contains(notes(), "4|") {
		t.Errorf("conflict: %d %s %s", status, b, notes())
	}

	// No primary key, views, keyless changes, bad ops and unknown columns are refused.
	for _, tc := range []struct {
		table string
		ch    Change
	}{
		{"logs", Change{Op: "delete", Key: map[string]*string{"msg": s("boot")}}},
		{"notes", Change{Op: "update", Key: map[string]*string{"body": s("theirs")}, Set: map[string]*string{"n": s("9")}}},
		{"notes", Change{Op: "insert", Key: map[string]*string{"id": s("1")}}},
		{"notes", Change{Op: "drop", Key: map[string]*string{"id": s("1")}}},
	} {
		if status, b := edit(tc.table, tc.ch); status != 400 {
			t.Errorf("%s %+v: %d %s", tc.table, tc.ch, status, b)
		}
	}
	if status, b := edit("notes", Change{Op: "update", Key: map[string]*string{"id": s("1")}, Set: map[string]*string{"nope": s("9")}}); status != 422 || !strings.Contains(b, "42703") {
		t.Errorf("unknown column: %d %s", status, b)
	}
	if status, _, err := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/fixture_a/edit", EditReq{Schema: "app", Table: "active_users", Changes: []Change{{Op: "delete", Key: map[string]*string{"id": s("1")}}}}); err != nil || status != 400 {
		t.Errorf("view edit: %d %v", status, err)
	}
	if psql(t, "fixture_b", `SELECT count(*) FROM public.notes`) != "3" {
		t.Errorf("refused edits changed rows: %s", notes())
	}

	// A row matches on every value as the grid shows it: boolean, char(n), inet,
	// bytea, jsonb, numeric and timestamptz included.
	full := func(r Result) map[string]*string {
		key := map[string]*string{}
		for i, c := range r.Columns {
			key[c.Name] = r.Rows[0][i]
		}
		return key
	}
	for _, tc := range []struct{ db, schema, table, op string }{
		{"fixture_b", "public", "notes", "delete"}, {"fixture_b", "public", "typed", "delete"}, {"fixture_a", "app", "users", "update"},
	} {
		r := e.rows(tc.db, RowsReq{Schema: tc.schema, Table: tc.table, Sort: "id"})
		ch := Change{Op: tc.op, Key: full(r)}
		if tc.op == "update" {
			ch.Set = map[string]*string{"big": cell(r, 0, "big")} // unchanged, so the fixture stays as it is
		}
		if status, b, err := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/"+tc.db+"/edit", EditReq{Schema: tc.schema, Table: tc.table, Changes: []Change{ch}}); err != nil || status != 200 {
			t.Errorf("%s %s by its loaded values: %d %s", tc.op, tc.table, status, b)
		}
	}

	// With editing on, the SQL box writes and commits.
	if status, res, ae := e.sql("UPDATE public.logs SET level = level"); status != 200 || res.Tag != "UPDATE 4" {
		t.Errorf("SQL box with editing on: %d %+v %+v", status, res, ae)
	}
	if status, _, ae := e.sql("CREATE TABLE public.sql_box_write (id int)"); status != 200 || psql(t, "fixture_a", "SELECT to_regclass('public.sql_box_write') IS NOT NULL") != "t" {
		t.Errorf("SQL box write not committed: %d %+v", status, ae)
	}
	psql(t, "fixture_a", "DROP TABLE public.sql_box_write")
}

func TestKeychain(t *testing.T) {
	dir := t.TempDir()
	// A plaintext password from before v0.5 moves into the keychain on load.
	os.WriteFile(dir+"/connections.json", []byte(`[{"id":"old1","name":"old","host":"h","password":"pre-v05"}]`), 0o600)
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Put(Conn{Name: "new", Host: "h", Password: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if file, _ := os.ReadFile(dir + "/connections.json"); strings.Contains(string(file), "pre-v05") || strings.Contains(string(file), "s3cret") {
		t.Errorf("password in the file: %s", file)
	}
	for id, want := range map[string]string{"old1": "pre-v05", c.ID: "s3cret"} {
		if got, err := keyring.Get(keyringService, id); got != want {
			t.Errorf("keychain %s: %q %v", id, got, err)
		}
	}
	// Reopening reads it back; deleting the connection removes it.
	s, _ = OpenStore(dir)
	if got, _ := s.Get(c.ID); got.Password != "s3cret" {
		t.Errorf("not read back: %q", got.Password)
	}
	s.Delete(c.ID)
	if _, err := keyring.Get(keyringService, c.ID); !errors.Is(err, keyring.ErrNotFound) {
		t.Errorf("left in the keychain: %v", err)
	}

	// Without a usable keychain, saving works and the password stays in the 0600 file.
	keyring.MockInitWithError(errors.New("no Secret Service"))
	defer keyring.MockInit()
	dir = t.TempDir()
	s, _ = OpenStore(dir)
	if _, err := s.Put(Conn{Name: "x", Host: "h", Password: "kept"}); err != nil {
		t.Fatal(err)
	}
	s, _ = OpenStore(dir)
	if file, _ := os.ReadFile(dir + "/connections.json"); !strings.Contains(string(file), "kept") || !s.List()[0].HasPassword {
		t.Errorf("password lost without a keychain: %s", file)
	}
}

const liteFixture = `
CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL, nickname TEXT, balance REAL, big INTEGER, created DATETIME, avatar BLOB, active BOOLEAN DEFAULT 1);
INSERT INTO users VALUES
  (1, 'ada@example.com', NULL, 1.5, 9223372036854775807, '2026-01-02 03:04:05.123456', x'deadbeef', 1),
  (2, 'bob@example.com', '', 0.0, -1, '1999-12-31', x'', 0),
  (3, 'cyd@example.com', 'cy', -2.25, 0, NULL, NULL, NULL),
  (4, 'dee@example.com', 'dee 100% _real_', NULL, 42, 'not a date', x'00', 1);
CREATE TABLE events (id INTEGER PRIMARY KEY, user_id INTEGER REFERENCES users (id), kind TEXT);
INSERT INTO events WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 250) SELECT n, n % 2 + 1, 'k' || (n % 3) FROM g;
CREATE INDEX events_user_kind_idx ON events (user_id, kind);
CREATE TABLE logs (msg TEXT, level INT);
INSERT INTO logs VALUES ('boot', 1), ('warn', 2);
CREATE VIEW active_users AS SELECT id, email FROM users WHERE active;
`

// liteSetup writes the SQLite fixture to a file and adds a connection to it.
func liteSetup(t *testing.T) (*env, string) {
	t.Helper()
	path := t.TempDir() + "/fixture.db"
	liteExec(t, path, liteFixture)
	e := serve(t)
	var c ConnView
	e.must("PUT", "/api/conns", Conn{Name: "lite", Engine: "sqlite", Path: path}, &c)
	e.conn, e.db = c.ID, "main"
	return e, path
}

// liteExec writes to the file directly, as another program would.
func liteExec(t *testing.T, path, sql string) {
	t.Helper()
	c, err := sqlite3.Open(path)
	if err == nil {
		err = c.Exec(sql)
		c.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func liteVal(t *testing.T, path, sql string) string {
	t.Helper()
	var res Result
	if err := (lite{path}).with(context.Background(), false, func(c *sqlite3.Conn) error { return liteQuery(c, sql, nil, 1, &res) }); err != nil {
		t.Fatal(err)
	}
	return *res.Rows[0][0]
}

func TestSQLite(t *testing.T) {
	e, path := liteSetup(t)
	ctx := context.Background()
	var v map[string]string
	e.must("POST", "/api/conns/test", Conn{Engine: "sqlite", Path: path}, &v)
	if !strings.HasPrefix(v["version"], "SQLite 3.") {
		t.Errorf("version %q", v["version"])
	}
	// A missing file is an error, and isn't created.
	if status, b, _ := e.call(ctx, "POST", "/api/conns/test", Conn{Engine: "sqlite", Path: path + ".nope"}); status == 200 {
		t.Errorf("missing file: %d %s", status, b)
	}
	if _, err := os.Stat(path + ".nope"); err == nil {
		t.Error("missing file was created")
	}

	var dbs []string
	var tree []Relation
	e.must("GET", "/api/c/"+e.conn+"/dbs", nil, &dbs)
	e.must("GET", "/api/c/"+e.conn+"/main/tree", nil, &tree)
	if fmt.Sprint(dbs, tree) != "[main] [{main active_users v 0} {main events r 0} {main logs r 0} {main users r 0}]" {
		t.Errorf("dbs and tree: %v %v", dbs, tree)
	}

	// Values are SQLite's own text, blobs \x hex; NULL and '' stay distinct.
	r := e.rows("main", RowsReq{Schema: "main", Table: "users"})
	for _, tc := range []struct {
		row       int
		col, want string
	}{
		{0, "balance", "1.5"}, {1, "balance", "0.0"}, {0, "big", "9223372036854775807"},
		{0, "created", "2026-01-02 03:04:05.123456"}, {1, "created", "1999-12-31"}, {3, "created", "not a date"},
		{0, "avatar", `\xdeadbeef`}, {1, "avatar", `\x`}, {1, "nickname", ""},
	} {
		if got := cell(r, tc.row, tc.col); got == nil || *got != tc.want {
			t.Errorf("row %d %s: %v, want %q", tc.row, tc.col, got, tc.want)
		}
	}
	if cell(r, 0, "nickname") != nil || cell(r, 2, "avatar") != nil || !r.Columns[0].PK || r.Columns[5].Type != "DATETIME" {
		t.Errorf("nulls, key or types: %+v", r.Columns)
	}

	// Search ignores case and takes % literally; filters compare as the column's type.
	for _, tc := range []struct {
		req  RowsReq
		want string
	}{
		{RowsReq{Q: "DEE"}, "4"},
		{RowsReq{Q: "100%"}, "4"},
		{RowsReq{Filters: []Filter{{"balance", ">", "1"}}}, "1"},
		{RowsReq{Filters: []Filter{{"created", "is null", ""}}}, "3"},
		{RowsReq{Filters: []Filter{{"email", "contains", "BOB"}}}, "2"},
		{RowsReq{Filters: []Filter{{"id", ">=", "3"}}, Sort: "id", Desc: true}, "4,3"},
	} {
		tc.req.Schema, tc.req.Table = "main", "users"
		if got := ids(e.rows("main", tc.req)); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.req, got, tc.want)
		}
	}
	if p := e.rows("main", RowsReq{Schema: "main", Table: "events", Page: 2}); len(p.Rows) != 50 || p.More || *p.Rows[0][0] != "201" {
		t.Errorf("last page: %d rows, more %v", len(p.Rows), p.More)
	}

	// The SQL tab runs one statement, read-only.
	if status, res, ae := e.sql("SELECT email, length(avatar) AS n FROM users WHERE id = 1; -- trailing comment"); status != 200 || res.Tag != "SELECT 1" || *cell(res, 0, "n") != "4" {
		t.Errorf("select: %d %+v %+v", status, res, ae)
	}
	for _, q := range []string{"SELECT 1; SELECT 2", "DELETE FROM users", "UPDATE users SET big = 1", "ATTACH 'other.db' AS o", "SELEC 1"} {
		if status, _, ae := e.sql(q); status == 200 || ae.Error == "" {
			t.Errorf("%q: %d %+v", q, status, ae)
		}
	}
	if n := liteVal(t, path, "SELECT count(*) || sum(big = 1) FROM users"); n != "40" {
		t.Errorf("SQL tab wrote: %s", n)
	}
	var hist []HistoryEntry
	if e.must("GET", "/api/c/"+e.conn+"/main/history", nil, &hist); len(hist) != 6 || hist[0].SQL != "SELEC 1" || hist[0].OK {
		t.Errorf("history: %+v", hist)
	}

	// Export streams every row; NULL is empty and '' is "".
	status, _, body := e.export(ctx, ExportReq{RowsReq: RowsReq{Schema: "main", Table: "users"}})
	if want := "id,email,nickname,balance,big,created,avatar,active\r\n" +
		"1,ada@example.com,,1.5,9223372036854775807,2026-01-02 03:04:05.123456,\\xdeadbeef,1\r\n" +
		`2,bob@example.com,"",0.0,-1,1999-12-31,\x,0` + "\r\n"; status != 200 || !strings.HasPrefix(string(body), want) {
		t.Errorf("export: %d\n%s", status, body)
	}
	if status, _, body := e.export(ctx, ExportReq{SQL: "SELECT count(*) AS n FROM events"}); status != 200 || string(body) != "n\r\n250\r\n" {
		t.Errorf("export SQL: %d %q", status, body)
	}

	// Structure: columns, indexes, and foreign keys both ways.
	var ev, us map[string]Result
	e.must("GET", "/api/c/"+e.conn+"/main/structure?schema=main&table=events", nil, &ev)
	e.must("GET", "/api/c/"+e.conn+"/main/structure?schema=main&table=users", nil, &us)
	if len(ev["columns"].Rows) != 3 || *ev["indexes"].Rows[0][0] != "events_user_kind_idx" ||
		*ev["foreignKeys"].Rows[0][0] != "FOREIGN KEY (user_id) REFERENCES users(id)" || *us["referencedBy"].Rows[0][0] != "events" {
		t.Errorf("structure: %+v %+v", ev, us["referencedBy"])
	}
}

func TestSQLiteEdit(t *testing.T) {
	e, path := liteSetup(t)
	s := func(v string) *string { return &v }
	edit := func(table string, ch ...Change) (int, string) {
		status, b, err := e.call(context.Background(), "POST", "/api/c/"+e.conn+"/main/edit", EditReq{Schema: "main", Table: table, Changes: ch})
		if err != nil {
			t.Fatal(err)
		}
		return status, string(b)
	}
	users := func() string {
		return liteVal(t, path, `SELECT group_concat(id || '|' || coalesce(nickname, 'NULL') || '|' || coalesce(big, 'NULL'), ' ') FROM (SELECT * FROM users ORDER BY id)`)
	}

	if status, b := edit("users", Change{Op: "delete", Key: map[string]*string{"id": s("1")}}); status != 400 || !strings.Contains(b, "editing is off") {
		t.Fatalf("edit without opt-in: %d %s", status, b)
	}
	e.must("PUT", "/api/conns", Conn{ID: e.conn, Name: "lite", Engine: "sqlite", Path: path, Editable: true}, nil)

	// Update, insert and delete; NULL, '' and 0 stay distinct and take the column's type.
	status, b := edit("users",
		Change{Op: "update", Key: map[string]*string{"id": s("1"), "nickname": nil}, Set: map[string]*string{"nickname": s(""), "big": s("0")}},
		Change{Op: "update", Key: map[string]*string{"id": s("2"), "nickname": s("")}, Set: map[string]*string{"nickname": nil}},
		Change{Op: "insert", Set: map[string]*string{"id": s("5"), "email": s("eve@example.com")}},
		Change{Op: "delete", Key: map[string]*string{"id": s("3"), "nickname": s("cy"), "created": nil}},
	)
	if want := "1||0 2|NULL|-1 4|dee 100% _real_|42 5|NULL|NULL"; status != 200 || users() != want || liteVal(t, path, "SELECT typeof(big) FROM users WHERE id = 1") != "integer" {
		t.Fatalf("apply: %d %s\n got %s\nwant %s", status, b, users(), want)
	}
	before := users()

	// All or nothing: a NOT NULL violation in the last change rolls back the first.
	if status, b := edit("users",
		Change{Op: "update", Key: map[string]*string{"id": s("1")}, Set: map[string]*string{"nickname": s("x")}},
		Change{Op: "update", Key: map[string]*string{"id": s("4")}, Set: map[string]*string{"email": nil}},
	); status != 422 || users() != before {
		t.Errorf("partial apply: %d %s %s", status, b, users())
	}

	// A concurrent change wins: nothing is applied.
	liteExec(t, path, `UPDATE users SET nickname = 'theirs' WHERE id = 1`)
	if status, b := edit("users",
		Change{Op: "delete", Key: map[string]*string{"id": s("5")}},
		Change{Op: "update", Key: map[string]*string{"id": s("1"), "nickname": s("")}, Set: map[string]*string{"nickname": s("mine")}},
	); status != 400 || !strings.Contains(b, "change 2: the row was changed") || !strings.Contains(users(), "1|theirs|0") || !strings.Contains(users(), "5|") {
		t.Errorf("conflict: %d %s %s", status, b, users())
	}

	// No primary key, views and unknown columns are refused.
	if status, b := edit("logs", Change{Op: "delete", Key: map[string]*string{"msg": s("boot")}}); status != 400 {
		t.Errorf("no key: %d %s", status, b)
	}
	if status, b := edit("active_users", Change{Op: "delete", Key: map[string]*string{"id": s("1")}}); status != 400 {
		t.Errorf("view: %d %s", status, b)
	}
	if status, b := edit("users", Change{Op: "update", Key: map[string]*string{"id": s("1")}, Set: map[string]*string{"nope": s("9")}}); status != 422 {
		t.Errorf("unknown column: %d %s", status, b)
	}

	// A row matches on every value as the grid shows it, blobs (as \x hex) included.
	r := e.rows("main", RowsReq{Schema: "main", Table: "users", Filters: []Filter{{"id", "=", "4"}}})
	key := map[string]*string{}
	for i, c := range r.Columns {
		key[c.Name] = r.Rows[0][i]
	}
	if status, b := edit("users", Change{Op: "delete", Key: key}); status != 200 || strings.Contains(users(), "4|") {
		t.Errorf("delete by loaded values: %d %s %s", status, b, users())
	}

	// With editing on, the SQL tab writes and commits.
	if status, _, ae := e.sql("DELETE FROM logs"); status != 200 || liteVal(t, path, "SELECT count(*) FROM logs") != "0" {
		t.Errorf("SQL tab with editing on: %d %+v", status, ae)
	}
}
