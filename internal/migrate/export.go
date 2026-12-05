package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// cmdExport is the rollback path: Postgres -> SQLite. The SQLite schema is reproduced from a template
// file (normally the original source, whose DDL is exactly what the old build expects), the rows come from Postgres
// converted back to the SQLite storage conventions (bool 0/1, dates as text 'YYYY-MM-DD HH:MM:SS.sssZ', NULL date as ”,
// JSON as text).
//
// Postgres is read inside one REPEATABLE READ READ ONLY transaction, so every table comes from the same snapshot even
// if writes continue (stop writes first anyway: rows written after the snapshot are not in the file). The file is
// written as OUT.part and renamed to OUT only when the export succeeded, so a failed run leaves no half-written OUT.
func cmdExport(o *options, out, template string) error {
	ctx := context.Background()
	if out == "" || template == "" {
		return fmt.Errorf("-out and -template are required")
	}
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("%s already exists", out)
	}
	part := out + ".part"
	if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the leftover %s: %w", part, err)
	}
	tpl, err := openSQLite(template, true)
	if err != nil {
		return err
	}
	defer tpl.Close()
	// Read the template's tables and look at what Postgres holds that the template cannot take BEFORE the
	// output file exists: a rollback that would drop user data fails here, leaving nothing behind.
	templateTables, err := sqliteTables(ctx, tpl)
	if err != nil {
		return err
	}
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return fmt.Errorf("start the snapshot transaction: %w", err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), "ROLLBACK") }()
	onlyPG, err := postgresOnlyTables(ctx, conn, templateTables)
	if err != nil {
		return err
	}
	if blocking := blockingTables(onlyPG); len(blocking) > 0 {
		return fmt.Errorf("rollback would drop data: these Postgres tables have rows and no table in the template %s: %s. "+
			"Make the template from the build being rolled back to (start that build once on an empty SQLite file), "+
			"or drop the tables first if their rows are expendable", template, strings.Join(blocking, ", "))
	}
	if err := refusePostgresOnlyColumnData(ctx, conn, tpl, templateTables); err != nil {
		return err
	}
	dst, err := openSQLite(part, false)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			dst.Close()
			os.Remove(part)
		}
	}()
	dst.SetMaxOpenConns(1)
	for _, p := range []string{"PRAGMA journal_mode = OFF", "PRAGMA synchronous = OFF", "PRAGMA foreign_keys = OFF", "PRAGMA locking_mode = EXCLUSIVE"} {
		if _, err := dst.ExecContext(ctx, p); err != nil {
			return err
		}
	}

	// 1. schema from the template: tables first, the rest (indexes, triggers, views) after the data
	type obj struct{ typ, name, sql string }
	rows, err := tpl.QueryContext(ctx, `SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY rowid`)
	if err != nil {
		return err
	}
	var tables, later []obj
	for rows.Next() {
		var ob obj
		if err := rows.Scan(&ob.typ, &ob.name, &ob.sql); err != nil {
			rows.Close()
			return err
		}
		if ob.typ == "table" {
			tables = append(tables, ob)
		} else {
			later = append(later, ob)
		}
	}
	rows.Close()
	for _, t := range tables {
		if _, err := dst.ExecContext(ctx, t.sql); err != nil {
			return fmt.Errorf("create table %s: %w", t.name, err)
		}
	}

	// 2. rows
	start := time.Now()
	var totalRows int64
	var skipped []string
	for _, t := range tables {
		pcols, err := pgColumns(ctx, conn, t.name)
		if err != nil {
			return err
		}
		if len(pcols) == 0 {
			skipped = append(skipped, t.name+" (no such table on Postgres)")
			continue
		}
		n, err := exportTable(ctx, o, conn, tpl, dst, t.name, pcols)
		if err != nil {
			return fmt.Errorf("export %s: %w", t.name, err)
		}
		totalRows += n
		fmt.Printf("  %-44s %9d rows\n", t.name, n)
	}
	// 3. indexes etc. after the data (faster, and unique violations surface here)
	failedIdx := 0
	for _, ob := range later {
		if _, err := dst.ExecContext(ctx, ob.sql); err != nil {
			failedIdx++
			fmt.Printf("  FAIL %s %s: %v\n", ob.typ, ob.name, err)
		}
	}
	// 4. Postgres tables with no SQLite equivalent: infrastructure only (the others failed the export above)
	fmt.Printf("export: %d tables, %d rows in %s; %d index/trigger/view statements failed\n", len(tables)-len(skipped), totalRows, time.Since(start).Round(time.Millisecond), failedIdx)
	if len(skipped) > 0 {
		fmt.Println("  not exported (template table without a Postgres table):", strings.Join(skipped, ", "))
	}
	if len(onlyPG) > 0 {
		var names []string
		for _, t := range onlyPG {
			names = append(names, fmt.Sprintf("%s (%d rows)", t.name, t.rows))
		}
		fmt.Println("  Postgres tables with no SQLite equivalent and no user data (not exported):", strings.Join(names, ", "))
	}
	if failedIdx > 0 {
		return fmt.Errorf("%d index definitions could not be created on the exported file", failedIdx)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close %s: %w", part, err)
	}
	committed = true
	if _, err := os.Stat(out); err == nil {
		os.Remove(part)
		return fmt.Errorf("%s appeared while exporting; the export was discarded", out)
	}
	if err := os.Rename(part, out); err != nil {
		os.Remove(part)
		return err
	}
	return nil
}

func exportTable(ctx context.Context, o *options, conn *pgx.Conn, tpl, dst *sql.DB, table string, pcols []pgCol) (int64, error) {
	// columns: template order; Postgres-only columns are dropped with a note; template-only columns take their default
	tinfo, err := tpl.QueryContext(ctx, "PRAGMA table_info("+qlite(table)+")")
	if err != nil {
		return 0, err
	}
	type tcol struct {
		name    string
		notNull bool
		dflt    sql.NullString
	}
	var tcols []tcol
	for tinfo.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := tinfo.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			tinfo.Close()
			return 0, err
		}
		tcols = append(tcols, tcol{name, notnull == 1, dflt})
	}
	tinfo.Close()
	byName := map[string]pgCol{}
	for _, c := range pcols {
		byName[c.Name] = c
	}
	var sel []string
	var use []pgCol
	var tuse []tcol
	for _, tc := range tcols {
		pc, ok := byName[tc.name]
		if !ok {
			continue
		}
		if pc.Kind == "json" {
			sel = append(sel, qident(pc.Name)+"::text")
		} else {
			sel = append(sel, qident(pc.Name))
		}
		use = append(use, pc)
		tuse = append(tuse, tc)
	}
	for _, pc := range pcols {
		found := false
		for _, tc := range tcols {
			if tc.name == pc.Name {
				found = true
			}
		}
		if !found {
			fmt.Printf("    note: %s.%s exists on Postgres only and is dropped\n", table, pc.Name)
		}
	}
	// _collections: keep the original SQLite index SQL (the Postgres copy is quoted for Postgres) and the template's field
	// list: a field added on Postgres after the cutover has no column in the template, and a definition without a column
	// fails every insert and update of the collection on the old build. The rules stay Postgres's.
	origIdx := map[string]string{}
	origFields := map[string]string{}
	keepRow := func(vals []any) bool { return true }
	switch table {
	case "_collections":
		r, err := tpl.QueryContext(ctx, "SELECT name, indexes, fields FROM _collections")
		if err == nil {
			for r.Next() {
				var n, i, f string
				_ = r.Scan(&n, &i, &f)
				origIdx[n], origFields[n] = i, f
			}
			r.Close()
		}
		// a collection the template does not know has no table to put its rows in: its definition must not come either,
		// or the old build starts with a collection and no table
		nameCol := -1
		for i, c := range use {
			if c.Name == "name" {
				nameCol = i
			}
		}
		keepRow = func(vals []any) bool {
			if nameCol < 0 {
				return true
			}
			_, ok := origIdx[fmt.Sprint(vals[nameCol])]
			return ok
		}
	case "_migrations":
		known := map[string]bool{}
		r, err := tpl.QueryContext(ctx, "SELECT file FROM _migrations")
		if err == nil {
			for r.Next() {
				var f string
				_ = r.Scan(&f)
				known[f] = true
			}
			r.Close()
		}
		// a migration the template build never applied stays unapplied: a later roll-forward then runs it
		fileCol := -1
		for i, c := range use {
			if c.Name == "file" {
				fileCol = i
			}
		}
		keepRow = func(vals []any) bool {
			if fileCol < 0 {
				return true
			}
			return known[fmt.Sprint(vals[fileCol])]
		}
	}
	defaults := make([]any, len(tuse))
	for i, tc := range tuse {
		if tc.dflt.Valid {
			var v any
			if err := dst.QueryRowContext(ctx, "SELECT "+tc.dflt.String).Scan(&v); err == nil {
				defaults[i] = v
			}
		}
	}

	rows, err := conn.Query(ctx, "SELECT "+strings.Join(sel, ", ")+" FROM "+qident(table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	ph := strings.TrimSuffix(strings.Repeat("?,", len(use)), ",")
	ins := "INSERT INTO " + qlite(table) + " (" + joinMap(tuse, func(c tcol) string { return qlite(c.name) }) + ") VALUES (" + ph + ")"
	nameIdx := -1
	idxIdx := -1
	fieldsIdx := -1
	for i, c := range use {
		if c.Name == "name" {
			nameIdx = i
		}
		if c.Name == "indexes" {
			idxIdx = i
		}
		if c.Name == "fields" {
			fieldsIdx = i
		}
	}
	var n int64
	tx, err := dst.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	stmt, err := tx.PrepareContext(ctx, ins)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		if !keepRow(vals) {
			continue
		}
		args := make([]any, len(vals))
		for i, v := range vals {
			args[i], err = toSQLite(use[i], v, defaults[i], tuse[i].notNull)
			if err != nil {
				tx.Rollback()
				return 0, fmt.Errorf("%s.%s: %w", table, use[i].Name, err)
			}
		}
		if table == "_collections" && nameIdx >= 0 {
			name := fmt.Sprint(vals[nameIdx])
			if orig, ok := origIdx[name]; ok && idxIdx >= 0 {
				args[idxIdx] = orig
			}
			if orig, ok := origFields[name]; ok && fieldsIdx >= 0 {
				args[fieldsIdx] = orig
			}
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			tx.Rollback()
			return 0, fmt.Errorf("insert: %w", err)
		}
		n++
		if n%50000 == 0 {
			if err := tx.Commit(); err != nil {
				return 0, err
			}
			if tx, err = dst.BeginTx(ctx, nil); err != nil {
				return 0, err
			}
			if stmt, err = tx.PrepareContext(ctx, ins); err != nil {
				return 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return 0, err
	}
	return n, tx.Commit()
}

// toSQLite converts a Postgres value to the SQLite storage convention PocketBase uses.
func toSQLite(c pgCol, v any, dflt any, notNull bool) (any, error) {
	if v == nil {
		if dflt != nil || !notNull {
			return dflt, nil
		}
		return nil, fmt.Errorf("NULL for a NOT NULL column without a default")
	}
	switch c.Kind {
	case "bool":
		if b, _ := v.(bool); b {
			return int64(1), nil
		}
		return int64(0), nil
	case "time":
		if t, ok := v.(interface{ UTC() time.Time }); ok {
			return t.UTC().Format("2006-01-02 15:04:05.000Z"), nil
		}
	case "json":
		if s, ok := v.(string); ok {
			// jsonb::text puts a space after ':' and ','; PocketBase writes compact JSON, so re-compact (keeps number text)
			var buf strings.Builder
			if err := compactJSON(&buf, s); err == nil {
				return buf.String(), nil
			}
			return s, nil
		}
	}
	return v, nil
}

func compactJSON(b *strings.Builder, s string) error {
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return err
	}
	var out strings.Builder
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			out.WriteByte(ch)
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
			out.WriteByte(ch)
		case ' ', '\n', '\t', '\r':
		default:
			out.WriteByte(ch)
		}
	}
	b.WriteString(out.String())
	return nil
}

// infrastructureTables are the Postgres tables that exist only because of the scale-out and hold no user
// data: the cron leases and the realtime bridge's tables. Rows in them are rebuilt by the running cluster,
// so an export back to SQLite may leave them behind. Any other Postgres table without a table in the template is user data.
var infrastructureTables = []string{"_burrowCronLeases"}

const infrastructurePrefix = "_realtime"

type pgOnlyTable struct {
	name string
	rows int64
}

func isInfrastructureTable(name string) bool {
	if strings.HasPrefix(name, infrastructurePrefix) {
		return true
	}
	for _, t := range infrastructureTables {
		if t == name {
			return true
		}
	}
	return false
}

// blockingTables are the tables of onlyPG that would lose user data: rows, and not infrastructure.
func blockingTables(onlyPG []pgOnlyTable) []string {
	var out []string
	for _, t := range onlyPG {
		if t.rows > 0 && !isInfrastructureTable(t.name) {
			out = append(out, fmt.Sprintf("%s (%d rows)", t.name, t.rows))
		}
	}
	return out
}

// postgresOnlyTables lists the Postgres tables the template has no table for, with their row counts.
func postgresOnlyTables(ctx context.Context, conn *pgx.Conn, templateTables []string) ([]pgOnlyTable, error) {
	inTemplate := map[string]bool{}
	for _, t := range templateTables {
		inTemplate[t] = true
	}
	rows, err := conn.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		if !inTemplate[n] && !strings.HasPrefix(n, "_burrow_migrate") {
			names = append(names, n)
		}
	}
	rows.Close()
	var out []pgOnlyTable
	for _, n := range names {
		var count int64
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+qident(n)).Scan(&count); err != nil {
			return nil, fmt.Errorf("count %s: %w", n, err)
		}
		out = append(out, pgOnlyTable{name: n, rows: count})
	}
	return out, nil
}

// isDefaultValue reports a value that holds nothing: dropping a column that only has these loses no data.
func isDefaultValue(kind string, v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case bool:
		return !x
	case string:
		switch kind {
		case "json":
			t := strings.TrimSpace(x)
			return t == "" || t == "null" || t == "{}" || t == "[]" || t == `""`
		default:
			return x == ""
		}
	case int32:
		return x == 0
	case int64:
		return x == 0
	case float64:
		return x == 0
	}
	return false
}

// refusePostgresOnlyColumnData stops the export when a column that exists on Postgres only (added after the cutover) holds
// anything but its default: the old build has no such column and the values would be dropped without a trace.
func refusePostgresOnlyColumnData(ctx context.Context, conn *pgx.Conn, tpl *sql.DB, templateTables []string) error {
	var lost []string
	for _, table := range templateTables {
		pcols, err := pgColumns(ctx, conn, table)
		if err != nil {
			return err
		}
		if len(pcols) == 0 {
			continue
		}
		tcols, err := sqliteColumns(ctx, tpl, table)
		if err != nil {
			return err
		}
		inTemplate := map[string]bool{}
		for _, c := range tcols {
			inTemplate[c] = true
		}
		for _, pc := range pcols {
			if inTemplate[pc.Name] {
				continue
			}
			sel := qident(pc.Name)
			if pc.Kind == "json" {
				sel += "::text"
			}
			rows, err := conn.Query(ctx, "SELECT DISTINCT "+sel+" FROM "+qident(table)+" LIMIT 1000")
			if err != nil {
				return err
			}
			held := false
			for rows.Next() {
				var v any
				if err := rows.Scan(&v); err != nil {
					rows.Close()
					return err
				}
				if !isDefaultValue(pc.Kind, v) {
					held = true
				}
			}
			rows.Close()
			if held {
				lost = append(lost, table+"."+pc.Name)
			}
		}
	}
	if len(lost) > 0 {
		return fmt.Errorf("rollback would drop data: these columns exist on Postgres only and hold values: %s. "+
			"Make the template from the build being rolled back to with these columns, or clear them if the values are expendable", strings.Join(lost, ", "))
	}
	return nil
}
