package core_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

// A connection caches the parameter types of the statements it ran. One that was in use while a column changed its type
// must not run them with the old types, neither on its own nor in a transaction (where a failed statement cannot be retried).
func TestBusyConnectionsForgetStatementsAfterACollectionChange(t *testing.T) {
	t.Parallel()

	for _, inTransaction := range []bool{false, true} {
		name := "single statement"
		if inTransaction {
			name = "transaction"
		}
		t.Run(name, func(t *testing.T) {
			app, _ := tests.NewTestApp()
			defer app.Cleanup()
			db := app.ConcurrentDB().(*dbx.DB)
			db.DB().SetMaxOpenConns(1)

			exec := func(b dbx.Builder, sql string) {
				t.Helper()
				if _, err := b.NewQuery(sql).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			count := func(b dbx.Builder, value any) error {
				return b.NewQuery(`SELECT count(*) FROM stale_items WHERE v = {:v}`).Bind(dbx.Params{"v": value}).Row(new(int))
			}
			exec(db, `CREATE TABLE stale_items (v numeric)`)

			// the only connection is in use when the collection changes, so it is not among the idle ones
			busy, err := db.DB().Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := busy.QueryRowContext(context.Background(), `SELECT count(*) FROM stale_items WHERE v = $1`, 1).Scan(new(int)); err != nil {
				t.Fatal(err)
			}
			if _, err := busy.ExecContext(context.Background(), `ALTER TABLE stale_items ALTER v TYPE text`); err != nil {
				t.Fatal(err)
			}
			core.ResetIdleDBConnections(app)
			busy.Close()

			if inTransaction {
				err = db.Transactional(func(tx *dbx.Tx) error { return count(tx, "abc") })
			} else {
				err = count(db, "abc")
			}
			if err != nil {
				t.Fatalf("the statement ran with the old type: %v", err)
			}
		})
	}
}

// A replica learns of another one's collection change a moment later. Until then a statement outside a transaction is
// described again when it fails with the old types.
func TestStaleParameterTypesAreDescribedAgain(t *testing.T) {
	// not parallel: a collection change in another test would replace the connection and hide a missing retry

	for name, s := range map[string]struct {
		from, to      string
		before, after any
	}{
		"number to text, not a number":   {"numeric", "text", 1, "abc"},
		"text to number, sent as text":   {"text", "numeric", "1", "1"},
		"text to number":                 {"text", "numeric", "1", 1},
		"bool to text":                   {"boolean", "text", true, "abc"},
		"bool to text, as an exact type": {"boolean", "text", "true", "abc"},
	} {
		t.Run(name, func(t *testing.T) {
			app, _ := tests.NewTestApp()
			defer app.Cleanup()
			db := app.ConcurrentDB().(*dbx.DB)
			db.DB().SetMaxOpenConns(1)

			count := func(value any) error {
				return db.NewQuery(`SELECT count(*) FROM stale_items WHERE v = {:v}`).Bind(dbx.Params{"v": value}).Row(new(int))
			}
			insert := func(value any) error {
				_, err := db.NewQuery(`INSERT INTO stale_items (v) VALUES ({:v})`).Bind(dbx.Params{"v": value}).Execute()
				return err
			}
			if _, err := db.NewQuery(`CREATE TABLE stale_items (v ` + s.from + `)`).Execute(); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(count(s.before), insert(s.before)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewQuery(`ALTER TABLE stale_items ALTER v TYPE ` + s.to + ` USING NULL`).Execute(); err != nil {
				t.Fatal(err)
			}
			if err := count(s.after); err != nil {
				t.Errorf("the select was not described again: %v", err)
			}
			if err := insert(s.after); err != nil {
				t.Errorf("the insert was not described again: %v", err)
			}
		})
	}
}

// When every connection is in use, requests wait for one. A collection change at that moment must not fail them.
func TestACollectionChangeDoesNotFailRequestsOnAFullPool(t *testing.T) {
	t.Parallel()
	app, _ := tests.NewTestApp()
	defer app.Cleanup()
	db := app.ConcurrentDB().(*dbx.DB)

	const open, callers, changes = 40, 50, 20
	db.DB().SetMaxOpenConns(open)
	db.DB().SetMaxIdleConns(open)

	var stop atomic.Bool
	var failed atomic.Pointer[error]
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			for !stop.Load() {
				if err := db.NewQuery(`SELECT 1`).Row(new(int)); err != nil {
					failed.Store(&err)
				}
			}
		})
	}
	for range changes {
		time.Sleep(10 * time.Millisecond)
		core.ResetIdleDBConnections(app)
	}
	stop.Store(true)
	wg.Wait()
	if err := failed.Load(); err != nil {
		t.Fatalf("a request failed: %v", *err)
	}
}
