package migrate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestBlockingTablesFailsOnUserDataWithoutATemplateTable(t *testing.T) {
	got := blockingTables([]pgOnlyTable{
		{"folders", 12},
		{"_burrowCronLeases", 40},
		{"_realtime_subscriptions", 9},
		{"_realtime_events", 100},
		{"empty_new_table", 0},
	})
	if len(got) != 1 || got[0] != "folders (12 rows)" {
		t.Fatalf("only folders may block the rollback, got %v", got)
	}
}

func TestBlockingTablesAllowsInfrastructureAndEmptyTables(t *testing.T) {
	if got := blockingTables([]pgOnlyTable{{"_burrowCronLeases", 1}, {"_realtime_x", 2}, {"folders", 0}}); len(got) != 0 {
		t.Fatalf("nothing blocks: %v", got)
	}
	if got := blockingTables(nil); len(got) != 0 {
		t.Fatalf("no tables, nothing blocks: %v", got)
	}
}

func TestInfrastructureTableNames(t *testing.T) {
	for name, want := range map[string]bool{
		"_burrowCronLeases": true, "_realtime": true, "_realtime_events": true,
		"folders": false, "burrowCronLeases": false, "my_burrowCronLeases": false, "tests": false,
	} {
		if isInfrastructureTable(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

// The rollback end to end against a real Postgres (PB_TEST_POSTGRES_DIRECT_URL, as the engine suite): a
// table with rows and no table in the template fails the export before any output exists; infrastructure
// tables with rows do not.
func TestExportRefusesToDropUserData(t *testing.T) {
	dsn := os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if dsn == "" {
		t.Skip("PB_TEST_POSTGRES_DIRECT_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	dbName := fmt.Sprintf("burrow_migrate_export_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)") }()

	o := &options{pgURL: dsn, dataDB: dbName, batch: 1000, parallel: 1}
	conn, err := o.pgConn(ctx, dbName)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, stmt := range []string{
		`CREATE TABLE tests (id text PRIMARY KEY)`,
		`CREATE TABLE "_burrowCronLeases" (id text PRIMARY KEY)`,
		`CREATE TABLE _realtime_events (id text PRIMARY KEY)`,
		`CREATE TABLE folders (id text PRIMARY KEY)`,
		`INSERT INTO tests VALUES ('t1')`,
		`INSERT INTO "_burrowCronLeases" VALUES ('c1')`,
		`INSERT INTO _realtime_events VALUES ('r1')`,
		`INSERT INTO folders VALUES ('f1')`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	template := filepath.Join(dir, "template.db")
	tdb, err := openSQLite(template, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tdb.Exec(`CREATE TABLE tests (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tdb.Close()

	out := filepath.Join(dir, "out.db")
	err = cmdExport(o, out, template)
	if err == nil || !strings.Contains(err.Error(), "folders (1 rows)") {
		t.Fatalf("the export must fail naming folders, got %v", err)
	}
	if strings.Contains(err.Error(), "_burrowCronLeases") || strings.Contains(err.Error(), "_realtime") {
		t.Fatalf("infrastructure tables must not be named: %v", err)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Fatal("a refused export left an output file behind")
	}

	// The template with a folders table takes the data: the export now succeeds.
	tdb, err = openSQLite(template, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tdb.Exec(`CREATE TABLE folders (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tdb.Close()
	if err := cmdExport(o, out, template); err != nil {
		t.Fatalf("export with a complete template: %v", err)
	}
	// An empty table with no template table is not user data.
	_ = os.Remove(out)
	if _, err := conn.Exec(ctx, `CREATE TABLE brand_new (id text)`); err != nil {
		t.Fatal(err)
	}
	if err := cmdExport(o, out, template); err != nil {
		t.Fatalf("an empty table must not block: %v", err)
	}
}

// exportFixture is a throwaway Postgres database and a template file, for the export tests.
func exportFixture(t *testing.T) (o *options, conn *pgx.Conn, template, out string) {
	t.Helper()
	dsn := os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if dsn == "" {
		t.Skip("PB_TEST_POSTGRES_DIRECT_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(ctx) })
	dbName := fmt.Sprintf("burrow_migrate_export_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)") })
	o = &options{pgURL: dsn, dataDB: dbName, batch: 1000, parallel: 1}
	conn, err = o.pgConn(ctx, dbName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	dir := t.TempDir()
	return o, conn, filepath.Join(dir, "template.db"), filepath.Join(dir, "out.db")
}

func execAll(t *testing.T, conn *pgx.Conn, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := conn.Exec(context.Background(), s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func makeTemplate(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := openSQLite(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// A column that exists on Postgres only holds data the old build cannot keep: the export refuses, naming it. A column that holds
// only defaults is dropped without complaint.
func TestExportRefusesToDropAPostgresOnlyColumnWithData(t *testing.T) {
	o, conn, template, out := exportFixture(t)
	execAll(t, conn,
		`CREATE TABLE tests (id text PRIMARY KEY, name text, added_later text, flag boolean, note jsonb)`,
		`INSERT INTO tests VALUES ('t1', 'a', 'kept on postgres only', false, '{}'), ('t2', 'b', '', false, 'null')`)
	makeTemplate(t, template, `CREATE TABLE tests (id TEXT PRIMARY KEY, name TEXT DEFAULT '')`)

	err := cmdExport(o, out, template)
	if err == nil || !strings.Contains(err.Error(), "tests.added_later") {
		t.Fatalf("the export must name tests.added_later, got %v", err)
	}
	if strings.Contains(err.Error(), "tests.flag") || strings.Contains(err.Error(), "tests.note") {
		t.Fatalf("default-only columns must not be named: %v", err)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Fatal("a refused export left a file behind")
	}
	execAll(t, conn, `UPDATE tests SET added_later = ''`)
	if err := cmdExport(o, out, template); err != nil {
		t.Fatalf("columns holding only defaults must not block: %v", err)
	}
}

// _collections takes the template's field list (a field added on Postgres has no column in the old build) and drops
// collections the template does not know; _migrations keeps only what the template build applied.
func TestExportLeavesOutCollectionsAndMigrationsTheTemplateDoesNotHave(t *testing.T) {
	o, conn, template, out := exportFixture(t)
	execAll(t, conn,
		`CREATE TABLE _collections (id text PRIMARY KEY, name text, fields text, indexes text, "listRule" text)`,
		`INSERT INTO _collections VALUES ('c1', 'tests', '[{"name":"id"},{"name":"added_later"}]', '[]', 'rule-from-postgres'),
			('c2', '_burrowCronLeases', '[{"name":"id"}]', '[]', NULL)`,
		`CREATE TABLE _migrations (file text PRIMARY KEY, applied bigint)`,
		`INSERT INTO _migrations VALUES ('1000_old.js', 1), ('1797800000__burrowCronLeases.go', 2)`)
	makeTemplate(t, template,
		"CREATE TABLE `_collections` (`id` TEXT PRIMARY KEY, `name` TEXT, `fields` TEXT, `indexes` TEXT, `listRule` TEXT)",
		"INSERT INTO _collections VALUES ('c1', 'tests', '[{\"name\":\"id\"}]', '[\"idx\"]', NULL)",
		"CREATE TABLE `_migrations` (`file` TEXT PRIMARY KEY, `applied` INTEGER)",
		"INSERT INTO _migrations VALUES ('1000_old.js', 1)")

	if err := cmdExport(o, out, template); err != nil {
		t.Fatal(err)
	}
	db, err := openSQLite(out, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var names []string
	rows, _ := db.Query(`SELECT name FROM _collections ORDER BY name`)
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	if strings.Join(names, ",") != "tests" {
		t.Fatalf("collections without a template entry must be left out, got %v", names)
	}
	var fields, rule string
	if err := db.QueryRow(`SELECT fields, coalesce(listRule, '') FROM _collections WHERE name = 'tests'`).Scan(&fields, &rule); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fields, "added_later") {
		t.Fatalf("the field list must be the template's, got %s", fields)
	}
	if rule != "rule-from-postgres" {
		t.Fatalf("the rules stay Postgres's, got %q", rule)
	}
	var files []string
	mrows, _ := db.Query(`SELECT file FROM _migrations ORDER BY file`)
	for mrows.Next() {
		var f string
		_ = mrows.Scan(&f)
		files = append(files, f)
	}
	mrows.Close()
	if strings.Join(files, ",") != "1000_old.js" {
		t.Fatalf("only migrations the template applied are kept, got %v", files)
	}
}

// The fallback time of -empty-autodate=updated is one value for the whole migration: required, stored with the copy state, the
// same in a resumed copy, and read back by verify. A default taken at process start made copy and verify disagree.
func TestFallbackTimeIsRequiredStoredAndReused(t *testing.T) {
	_, conn, _, _ := exportFixture(t)
	ctx := context.Background()
	defer func(a string, f time.Time) { emptyAutodate, fallbackTime = a, f }(emptyAutodate, fallbackTime)

	emptyAutodate, fallbackTime = "fail", time.Time{}
	if err := resolveFallbackTime(ctx, conn, true); err != nil {
		t.Fatalf("the policy fail needs no fallback time: %v", err)
	}

	emptyAutodate, fallbackTime = "updated", time.Time{}
	if err := resolveFallbackTime(ctx, conn, true); err == nil || !strings.Contains(err.Error(), "-fallback-time is required") {
		t.Fatalf("copy without a fallback time must fail, got %v", err)
	}

	first := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	fallbackTime = first
	if err := resolveFallbackTime(ctx, conn, true); err != nil {
		t.Fatal(err)
	}

	// a resumed copy and verify, with no flag, use the stored value
	for _, save := range []bool{true, false} {
		fallbackTime = time.Time{}
		if err := resolveFallbackTime(ctx, conn, save); err != nil {
			t.Fatal(err)
		}
		if !fallbackTime.Equal(first) {
			t.Fatalf("stored value not used: %v", fallbackTime)
		}
	}

	// another value is refused: runs of one migration must agree
	fallbackTime = first.Add(time.Hour)
	if err := resolveFallbackTime(ctx, conn, true); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("a different value must be refused, got %v", err)
	}
}
