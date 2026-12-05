package migrate

import (
	"os"
	"strings"
	"testing"
)

func TestRewriteIndex(t *testing.T) {
	bools := map[string]bool{"active": true, "archived": true}
	for _, tc := range []struct{ name, in, want string }{
		{"backticks become double quotes",
			"CREATE INDEX `idx_a` ON `posts` (`title`)",
			`CREATE INDEX "idx_a" ON "posts" ("title")`},
		{"brackets become double quotes",
			"CREATE INDEX [idx_a] ON [posts] ([title])",
			`CREATE INDEX "idx_a" ON "posts" ("title")`},
		{"collate nocase",
			"CREATE INDEX idx ON posts (title COLLATE NOCASE)",
			`CREATE INDEX idx ON posts (title COLLATE "nocase")`},
		{"boolean column = 1",
			"CREATE INDEX idx ON posts (title) WHERE active = 1",
			"CREATE INDEX idx ON posts (title) WHERE active = TRUE"},
		{"boolean column == 0, IS NOT 1, <> 0, quoted",
			"CREATE INDEX idx ON posts (title) WHERE active == 0 AND `archived` IS NOT 1 AND active <> 0",
			`CREATE INDEX idx ON posts (title) WHERE active = FALSE AND "archived" IS NOT TRUE AND active <> FALSE`},
		{"integer column is left alone",
			"CREATE INDEX idx ON posts (title) WHERE n >= 1 AND n = 0",
			"CREATE INDEX idx ON posts (title) WHERE n >= 1 AND n = 0"},
		{"string literal is never changed",
			"CREATE UNIQUE INDEX idx ON posts (title) WHERE t = 'a = 1' AND active = 1",
			"CREATE UNIQUE INDEX idx ON posts (title) WHERE t = 'a = 1' AND active = TRUE"},
		{"literal with quote, backtick and the word NOCASE",
			"CREATE INDEX idx ON posts (title) WHERE t = 'it''s `x` COLLATE NOCASE = 1'",
			"CREATE INDEX idx ON posts (title) WHERE t = 'it''s `x` COLLATE NOCASE = 1'"},
		{"other numbers on a boolean column stay",
			"CREATE INDEX idx ON posts (title) WHERE active = 10",
			"CREATE INDEX idx ON posts (title) WHERE active = 10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteIndex(tc.in, bools); got != tc.want {
				t.Fatalf("\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestRewriteIndexWithoutBoolColumns(t *testing.T) {
	in := "CREATE INDEX idx ON posts (title) WHERE active = 1"
	if got := rewriteIndex(in, nil); got != in {
		t.Fatalf("no known boolean columns: nothing to rewrite, got %s", got)
	}
}

func TestBoolColumns(t *testing.T) {
	c := sourceCollection{Import: map[string]any{"fields": []any{
		map[string]any{"name": "Active", "type": "bool"},
		map[string]any{"name": "n", "type": "number"},
	}}}
	got := boolColumns(c)
	if !got["active"] || got["n"] || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestIndexSignatureMatchesPostgresIndexdef(t *testing.T) {
	src := rewriteIndex("CREATE UNIQUE INDEX `idx` ON `posts` (`slug`) WHERE t = 'a = 1' AND active = 1 AND n > -1", map[string]bool{"active": true})
	pg := `CREATE UNIQUE INDEX idx ON public.posts USING btree (slug) WHERE ((t = 'a = 1'::text) AND (active = true) AND (n > '-1'::integer))`
	if a, b := signatureOf(src), signatureOf(pg); !a.equal(b) {
		t.Fatalf("same index, different signatures:\n%+v\n%+v", a, b)
	}
	// a predicate whose literal was changed by a bad rewrite is caught
	bad := `CREATE UNIQUE INDEX idx ON public.posts USING btree (slug) WHERE ((t = 'a = TRUE'::text) AND (active = true) AND (n > '-1'::integer))`
	if signatureOf(src).equal(signatureOf(bad)) {
		t.Fatal("a changed string literal must not match")
	}
	notUnique := `CREATE INDEX idx ON public.posts USING btree (slug) WHERE ((t = 'a = 1'::text) AND (active = true) AND (n > '-1'::integer))`
	if signatureOf(src).equal(signatureOf(notUnique)) {
		t.Fatal("unique and non-unique must not match")
	}
}

func TestPgDSN(t *testing.T) {
	o := &options{pgURL: "postgres://u:p%2Fss@db.example:5433/postgres?sslmode=require"}
	got, err := o.pgDSN("burrow_data")
	if err != nil {
		t.Fatal(err)
	}
	if got != "postgres://u:p%2Fss@db.example:5433/burrow_data?sslmode=require" {
		t.Fatalf("got %s", got)
	}
	for _, bad := range []string{
		"host=db.example dbname=prod user=u password=secret",
		"",
		"mysql://u@h/db",
		"postgres:///db", // no host: would fall back to the socket and PG* defaults
	} {
		if _, err := (&options{pgURL: bad}).pgDSN("x"); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestRedactErr(t *testing.T) {
	err := redactErr(errString("connect to postgres://u:s3cret@h/db failed"), "postgres://u:s3cret@h/db")
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("password not redacted: %v", err)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestCheckQuiescent(t *testing.T) {
	dir := t.TempDir()
	db := dir + "/data.db"
	if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkQuiescent(db); err != nil {
		t.Fatalf("no -wal: %v", err)
	}
	if err := os.WriteFile(db+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkQuiescent(db); err != nil {
		t.Fatalf("empty -wal: %v", err)
	}
	if err := os.WriteFile(db+"-wal", []byte("frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkQuiescent(db); err == nil {
		t.Fatal("a non-empty -wal must be refused")
	}
}

func TestRunRejectsBadFlagsAsUsage(t *testing.T) {
	err := Run([]string{"copy", "-no-such-flag"})
	if err == nil || !strings.Contains(err.Error(), ErrBadFlags.Error()) {
		t.Fatalf("got %v", err)
	}
}

// The signature of a rewritten index equals the signature Postgres reports for it in pg_indexes.
func TestIndexSignatureAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if dsn == "" {
		t.Skip("PB_TEST_POSTGRES_DIRECT_URL is not set")
	}
	ctx := t.Context()
	conn, err := (&options{pgURL: dsn}).pgConn(ctx, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE sigt (slug text, t text, active boolean, n integer, f double precision)`); err != nil {
		t.Fatal(err)
	}
	src := "CREATE UNIQUE INDEX `sigt_idx` ON `sigt` (`slug`) WHERE t = 'a = 1' AND active = 1 AND n > -1 AND f >= 2.5 AND n IS NOT NULL"
	rw := rewriteIndex(src, map[string]bool{"active": true})
	if _, err := tx.Exec(ctx, rw); err != nil {
		t.Fatalf("%s: %v", rw, err)
	}
	var def string
	if err := tx.QueryRow(ctx, "SELECT indexdef FROM pg_indexes WHERE indexname = 'sigt_idx'").Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !signatureOf(rw).equal(signatureOf(def)) {
		t.Fatalf("signatures differ:\n%s %+v\n%s %+v", rw, signatureOf(rw), def, signatureOf(def))
	}
}
