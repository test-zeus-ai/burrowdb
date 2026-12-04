package server

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/dbx"
)

// After another connection adds a column, a pooled connection's cached description of `SELECT *` is stale and
// PostgreSQL rejects the next run once. Outside a transaction the query is sent again and succeeds.
func TestStaleDescriptionIsRetriedOutsideATransaction(t *testing.T) {
	direct := os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if direct == "" {
		t.Skip("PB_TEST_POSTGRES_DIRECT_URL not set")
	}
	admin, err := sql.Open("pgx", direct)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("dbx_stale_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")

	u, _ := url.Parse(direct)
	u.Path = "/" + name
	q := u.Query()
	q.Set("default_query_exec_mode", "cache_describe")
	u.RawQuery = q.Encode()

	db, err := dbx.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.DB().SetMaxOpenConns(1) // one connection, so the stale description is certainly reused
	other, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	if _, err := db.NewQuery(`CREATE TABLE items (id TEXT PRIMARY KEY, n INT DEFAULT 1, flag BOOLEAN DEFAULT false, at TIMESTAMPTZ DEFAULT now())`).Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewQuery(`INSERT INTO items (id) VALUES ('a')`).Execute(); err != nil {
		t.Fatal(err)
	}
	read := func() (dbx.NullStringMap, error) {
		row := dbx.NullStringMap{}
		return row, db.NewQuery(`SELECT "items".* FROM "items" WHERE "id" = {:id}`).Bind(dbx.Params{"id": "a"}).One(row)
	}
	if _, err := read(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`ALTER TABLE items ADD COLUMN title TEXT DEFAULT 'x'`); err != nil {
		t.Fatal(err)
	}
	row, err := read()
	if err != nil {
		t.Fatalf("the stale description must be retried: %v", err)
	}
	if _, ok := row["title"]; !ok {
		t.Fatalf("the retried read must see the new column, got %v", row)
	}

	// Inside a transaction the error is returned (it aborts the transaction); the caller retries the transaction.
	if _, err := other.Exec(`ALTER TABLE items ADD COLUMN body TEXT`); err != nil {
		t.Fatal(err)
	}
	err = db.Transactional(func(tx *dbx.Tx) error {
		return tx.NewQuery(`SELECT "items".* FROM "items" WHERE "id" = 'a'`).One(dbx.NullStringMap{})
	})
	if err != nil && !dbx.IsStaleDescription(err) {
		t.Fatalf("unexpected error in a transaction: %v", err)
	}
}

func TestIsStaleDescription(t *testing.T) {
	for msg, want := range map[string]bool{
		"ERROR: bind message has 4 result formats but query has 5 columns (SQLSTATE 08P01)": true,
		"ERROR: cached plan must not change result type (SQLSTATE 0A000)":                   true,
		"ERROR: relation \"x\" does not exist":                                              false,
	} {
		if got := dbx.IsStaleDescription(fmt.Errorf("%s", msg)); got != want {
			t.Errorf("%q: got %v", msg, got)
		}
	}
	if dbx.IsStaleDescription(nil) {
		t.Error("nil is not stale")
	}
}
