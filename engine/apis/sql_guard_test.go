package apis

import (
	"strings"
	"testing"
)

func TestCheckSQLDenyList(t *testing.T) {
	t.Parallel()

	denied := []string{
		"select pg_read_file('/etc/passwd',0,50)",
		"SELECT PG_READ_BINARY_FILE ('/etc/passwd')",
		"select * from pg_ls_dir('.')",
		"select query_to_xml('select pg_read'||'_file(1)', true, true, '')",
		"COPY (select 1) TO PROGRAM 'id > /tmp/x'",
		"  copy posts from '/etc/passwd'",
		"select 1; copy posts to stdout",
		"DO $$ BEGIN EXECUTE 'co'||'py x to program ''id'''; END $$",
		"LOAD 'plpgsql'",
		"ALTER SYSTEM SET log_statement = 'all'",
		"create extension dblink",
		"CREATE OR REPLACE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'",
		"create trusted procedural language plperlu",
		"select dblink_exec('x', 'y')",
		"select lo_import('/etc/passwd')",
		"SET ROLE postgres",
		"set session authorization postgres",
		"create role evil superuser",
		"grant all on posts to public",
		"SET statement_timeout = 1",
		"set search_path to public",
		"RESET statement_timeout",
		"select set_config('statement_timeout', '1', false)",
		"drop database burrow_data",
	}
	for _, q := range denied {
		if err := checkSQLDenyList(q); err == nil {
			t.Errorf("expected %q to be refused", q)
		}
	}

	allowed := []string{
		"select 1",
		"select * from posts where title = 'copy that; do it'",
		"select * from posts where title = 'set role x'",
		"-- copy\nselect 1",
		"/* alter system */ select 1",
		"create table t(id int primary key)",
		"insert into t(id) values (1)",
		"SET LOCAL statement_timeout = 1000",
		"set transaction read only",
		`select "do" from t`,
		"with x as (insert into t(id) values (2) returning id) select * from x",
		"select $tag$ grant all $tag$",
		"select reset_count from stats",
	}
	for _, q := range allowed {
		if err := checkSQLDenyList(q); err != nil {
			t.Errorf("expected %q to be allowed, got %v", q, err)
		}
	}
}

func TestClassifySQL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		q        string
		readOnly bool
		rows     bool
	}{
		{"select 1", true, true},
		{"  (select 1) union (select 2)", true, true},
		{"SELECT * FROM t FOR UPDATE", false, true},
		{"select * into newt from t", false, true},
		{"with x as (select 1) select * from x", true, true},
		{"WITH x AS (INSERT INTO t(id) VALUES (1) RETURNING id) SELECT * FROM x", false, true},
		{"with x as (select 'insert') select * from x", true, true},
		{"values (1),(2)", true, true},
		{"show statement_timeout", true, true},
		{"explain select 1", true, true},
		{"explain analyze delete from t", false, true},
		{"insert into t(id) values (1)", false, false},
		{"insert into t(id) values (1) returning id", false, true},
		{"create table t(id int)", false, false},
		{"invalid", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		k := classifySQL(c.q)
		if k.readOnly != c.readOnly || k.returnsRows != c.rows {
			t.Errorf("%q: got readOnly=%v rows=%v, want readOnly=%v rows=%v", c.q, k.readOnly, k.returnsRows, c.readOnly, c.rows)
		}
	}
}

func TestStripSQLLiterals(t *testing.T) {
	t.Parallel()

	got := stripSQLLiterals("select 'it''s copy', E'a\\'b', \"col\", $$ do $$ -- grant\n/* revoke /* nested */ */ from t")
	for _, word := range []string{"copy", "do", "grant", "revoke", "col", "it"} {
		if strings.Contains(" "+got+" ", " "+word+" ") {
			t.Errorf("literal or comment text %q survived: %q", word, got)
		}
	}
	if !strings.Contains(got, "from t") {
		t.Errorf("statement text lost: %q", got)
	}
}

func TestSQLConsoleGuardEnv(t *testing.T) {
	cases := map[string]sqlConsoleMode{"": sqlConsoleReadWrite, "readwrite": sqlConsoleReadWrite, "OFF": sqlConsoleOff, "readonly": sqlConsoleReadOnly}
	for v, want := range cases {
		t.Setenv("BURROW_SQL_CONSOLE", v)
		if got := sqlConsoleGuardFor(nil).mode; got != want {
			t.Errorf("BURROW_SQL_CONSOLE=%q: got %v, want %v", v, got, want)
		}
	}
	t.Setenv("BURROW_SQL_CONSOLE_TIMEOUT", "1h")
	if got := sqlConsoleGuardFor(nil).timeout; got != runSQLMaxTimeout {
		t.Errorf("timeout above the maximum: got %v", got)
	}
	t.Setenv("BURROW_SQL_CONSOLE_TIMEOUT", "5s")
	if got := sqlConsoleGuardFor(nil).timeout.Seconds(); got != 5 {
		t.Errorf("timeout: got %v", got)
	}
}
