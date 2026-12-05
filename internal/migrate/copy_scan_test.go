package migrate

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The copy reads in physical (rowid) order with the id as the conflict key, and cuts a batch by bytes as well as by rows, so a
// table of large rows is not held in memory 10,000 rows at a time.
func TestCopyReadsByRowidAndCapsABatchByBytes(t *testing.T) {
	o, conn, _, _ := exportFixture(t)
	ctx := context.Background()
	src, err := openSQLite(filepath.Join(t.TempDir(), "src.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Exec("CREATE TABLE `items` (`id` TEXT PRIMARY KEY, `body` TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("CREATE TABLE `keyed` (`id` TEXT PRIMARY KEY, `body` TEXT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	rnd := rand.New(rand.NewSource(7))
	body := strings.Repeat("x", 1024)
	const n = 25
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%015x", rnd.Int63()) // random ids: id order is not insertion order
		for _, tbl := range []string{"items", "keyed"} {
			if _, err := src.Exec("INSERT INTO `"+tbl+"` VALUES (?, ?)", id, body); err != nil {
				t.Fatal(err)
			}
		}
	}
	execAll(t, conn,
		`CREATE TABLE items (id text PRIMARY KEY, body text NOT NULL DEFAULT '')`,
		`CREATE TABLE keyed (id text PRIMARY KEY, body text NOT NULL DEFAULT '')`)
	if err := ensureState(ctx, conn); err != nil {
		t.Fatal(err)
	}

	if got := scanKey(ctx, src, "items", "id"); got != "_rowid_" {
		t.Fatalf("a rowid table is read by rowid, got %q", got)
	}
	if got := scanKey(ctx, src, "keyed", "id"); got != "id" {
		t.Fatalf("a WITHOUT ROWID table is read by its key, got %q", got)
	}

	saved := maxBatchBytes
	maxBatchBytes = 5 * 1024 // about five rows
	defer func() { maxBatchBytes = saved }()
	for _, table := range []string{"items", "keyed"} {
		rg := keyRange{Table: table, Idx: 0}
		if _, err := conn.Exec(ctx, "INSERT INTO "+stateTable+" (tbl, src_table, idx) VALUES ($1, $2, 0)", rg.stateKey(), table); err != nil {
			t.Fatal(err)
		}
		copied, _, err := copyRange(ctx, o, src, rg, stats{})
		if err != nil {
			t.Fatal(err)
		}
		if copied != n {
			t.Fatalf("%s: copied %d of %d", table, copied, n)
		}
		var rows, distinct int
		if err := conn.QueryRow(ctx, "SELECT count(*), count(DISTINCT id) FROM "+qident(table)).Scan(&rows, &distinct); err != nil {
			t.Fatal(err)
		}
		if rows != n || distinct != n {
			t.Fatalf("%s: %d rows, %d distinct", table, rows, distinct)
		}
	}
	// the resume key of the rowid table is the highest rowid, an integer, not an id
	var last string
	if err := conn.QueryRow(ctx, "SELECT last_key FROM "+stateTable+" WHERE tbl = 'items#0'").Scan(&last); err != nil {
		t.Fatal(err)
	}
	if _, err := strconv.ParseInt(last, 10, 64); err != nil || last != strconv.Itoa(n) {
		t.Fatalf("last_key of the rowid scan = %q, want %d", last, n)
	}
}

// The preflight finds, on the snapshot, what Postgres will refuse at COPY, and counts the NULs a JSON column can take.
func TestPreflightFindsInvalidUTF8AndNulInTextColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "src.db")
	src, err := openSQLite(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("CREATE TABLE `docs` (`id` TEXT PRIMARY KEY, `title` TEXT, `meta` JSON)"); err != nil {
		t.Fatal(err)
	}
	insert := func(id string, title, meta any) {
		if _, err := src.Exec("INSERT INTO docs VALUES (?, ?, ?)", id, title, meta); err != nil {
			t.Fatal(err)
		}
	}
	insert("ok", "fine", `{"a":1}`)
	insert("nul_json", "fine", "{\"a\":\"x\x00y\"}")
	insert("nul_text", "bad\x00title", `{}`)
	insert("bad_utf8", []byte{0xff, 0xfe, 'a'}, `{}`)
	src.Close()

	problems, nulJSON, err := func() ([]string, int, error) {
		db, err := openSQLite(path, true)
		if err != nil {
			return nil, 0, err
		}
		defer db.Close()
		return preflightTable(context.Background(), db, "docs")
	}()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(problems, "\n")
	if !strings.Contains(got, "docs.title: NUL byte in a text column: 1 rows (first id nul_text)") {
		t.Errorf("the NUL in a text column was not reported:\n%s", got)
	}
	if !strings.Contains(got, "docs.title: invalid UTF-8: 1 rows (first id bad_utf8)") {
		t.Errorf("the invalid UTF-8 was not reported:\n%s", got)
	}
	if strings.Contains(got, "meta") || strings.Contains(got, "nul_json") {
		t.Errorf("a NUL in a JSON column is handled by -json-nul, not a problem:\n%s", got)
	}
	if nulJSON != 1 {
		t.Errorf("one NUL in JSON expected, got %d", nulJSON)
	}
	if err := cmdPreflight(&options{sqlitePath: path}); err == nil {
		t.Error("the command must fail while problems exist")
	}
}
