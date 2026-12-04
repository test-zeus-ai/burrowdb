package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/pocketbase/pocketbase/core"
	_ "github.com/pocketbase/pocketbase/migrations" // registers the system migrations
	"github.com/pocketbase/pocketbase/tools/dbutils"
)

// bootApp opens the Postgres-backed PocketBase app on the (possibly empty) target. Bootstrap creates the databases
// if needed and runs the system migrations, so the generated DDL is exactly what the API expects.
func bootApp(o *options, auxDB string) (*core.BaseApp, func(), error) {
	dir, err := os.MkdirTemp("", "burrow-migrate-pbdata-")
	if err != nil {
		return nil, nil, err
	}
	app := core.NewBaseApp(core.BaseAppConfig{
		DataDir:           dir,
		PostgresURL:       o.pgURL,
		PostgresDirectURL: o.pgURL,
		PostgresDataDB:    o.dataDB,
		PostgresAuxDB:     auxDB,
		DataMaxOpenConns:  10,
		DataMaxIdleConns:  2,
		AuxMaxOpenConns:   2,
		AuxMaxIdleConns:   1,
	})
	if err := app.Bootstrap(); err != nil {
		os.RemoveAll(dir)
		return nil, nil, fmt.Errorf("bootstrap target: %w", err)
	}
	return app, func() { app.ResetBootstrapState(); os.RemoveAll(dir) }, nil
}

// sourceCollection is one row of the source _collections table in import form.
type sourceCollection struct {
	Name    string
	System  bool
	Indexes []string
	Import  map[string]any
}

func readSourceCollections(ctx context.Context, db *sql.DB) ([]sourceCollection, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, system, type, name, fields, indexes, listRule, viewRule, createRule, updateRule, deleteRule, options FROM _collections ORDER BY created, name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceCollection
	for rows.Next() {
		var id, typ, name, fields, indexes, options string
		var system int64
		var lr, vr, cr, ur, dr sql.NullString
		if err := rows.Scan(&id, &system, &typ, &name, &fields, &indexes, &lr, &vr, &cr, &ur, &dr, &options); err != nil {
			return nil, err
		}
		m := map[string]any{"id": id, "system": system != 0, "type": typ, "name": name}
		var f []any
		if err := json.Unmarshal([]byte(fields), &f); err != nil {
			return nil, fmt.Errorf("collection %s fields: %w", name, err)
		}
		m["fields"] = f
		var idx []string
		if err := json.Unmarshal([]byte(indexes), &idx); err != nil {
			return nil, fmt.Errorf("collection %s indexes: %w", name, err)
		}
		ns := func(s sql.NullString) any {
			if s.Valid {
				return s.String
			}
			return nil
		}
		m["listRule"], m["viewRule"], m["createRule"], m["updateRule"], m["deleteRule"] = ns(lr), ns(vr), ns(cr), ns(ur), ns(dr)
		var opts map[string]any
		if options != "" {
			if err := json.Unmarshal([]byte(options), &opts); err != nil {
				return nil, fmt.Errorf("collection %s options: %w", name, err)
			}
		}
		for k, v := range opts { // type specific options are flat in the import format
			m[k] = v
		}
		out = append(out, sourceCollection{Name: name, System: system != 0, Indexes: idx, Import: m})
	}
	return out, rows.Err()
}

var (
	reWhere   = regexp.MustCompile(`(?is)\bWHERE\b(.*)$`)
	reEq1     = regexp.MustCompile(`(?i)(=|IS)\s*1\b`)
	reEq0     = regexp.MustCompile(`(?i)(=|IS)\s*0\b`)
	reNotEq1  = regexp.MustCompile(`(?i)(!=|<>)\s*1\b`)
	reNotEq0  = regexp.MustCompile(`(?i)(!=|<>)\s*0\b`)
	reNoCaseQ = regexp.MustCompile("(?i)COLLATE\\s+NOCASE")
)

// rewriteIndex turns stored SQLite index SQL into Postgres: backtick identifiers become double quoted, integer
// boolean literals in a partial index predicate become TRUE/FALSE.
func rewriteIndex(sqlText string) string {
	s := strings.ReplaceAll(sqlText, "`", `"`)
	s = reNoCaseQ.ReplaceAllString(s, `COLLATE "nocase"`)
	if loc := reWhere.FindStringIndex(s); loc != nil {
		head, tail := s[:loc[0]], s[loc[0]:]
		tail = reNotEq1.ReplaceAllString(tail, "$1 TRUE")
		tail = reNotEq0.ReplaceAllString(tail, "$1 FALSE")
		tail = reEq1.ReplaceAllString(tail, "$1 TRUE")
		tail = reEq0.ReplaceAllString(tail, "$1 FALSE")
		s = head + tail
	}
	return s
}

func cmdSchema(o *options, auxDB string, withIndexes bool) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	cols, err := readSourceCollections(ctx, src)
	if err != nil {
		return err
	}
	app, done, err := bootApp(o, auxDB)
	if err != nil {
		return err
	}
	defer done()

	toImport := make([]map[string]any, 0, len(cols))
	for _, c := range cols {
		m := c.Import
		if !c.System && !withIndexes {
			m["indexes"] = []string{} // indexes are created after the data load
		} else {
			rewritten := make([]string, 0, len(c.Indexes))
			for _, i := range c.Indexes {
				rewritten = append(rewritten, rewriteIndex(i))
			}
			m["indexes"] = rewritten
		}
		toImport = append(toImport, m)
	}
	if err := app.ImportCollections(toImport, false); err != nil {
		return fmt.Errorf("import collections: %w", err)
	}
	fmt.Printf("schema: %d collections imported into %s (indexes deferred: %v)\n", len(cols), o.dataDB, !withIndexes)
	return nil
}

type indexResult struct {
	Collection string `json:"collection"`
	SQL        string `json:"sql"`
	Error      string `json:"error,omitempty"`
}

// cmdIndexes creates the deferred secondary indexes. The stored index SQL of every collection is rewritten for Postgres
// and executed directly, several sessions at once (CREATE INDEX takes a SHARE lock, so indexes of one table can be built
// concurrently), each with a large maintenance_work_mem and parallel index workers on the server. Afterwards the
// collections' stored `indexes` lists are updated to match what now exists, which is exactly what PocketBase writes
// when it saves a collection. Constraint checks are not deferred: there are no foreign keys, and a unique index
// validates the data while it is built.
func cmdIndexes(o *options, auxDB string) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	cols, err := readSourceCollections(ctx, src)
	if err != nil {
		return err
	}
	ctl, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return err
	}
	defer ctl.Close(ctx)

	// Two source index names that are the same in their first 63 bytes become one index name on Postgres: the second would be
	// skipped as "already present" and verify, which compares names, would not notice. Stop before anything is built.
	if clashes := truncatedNameClashes(cols); len(clashes) > 0 {
		return fmt.Errorf("index names that collide after Postgres truncates them to 63 bytes (rename one in the source, or shorten it with a migration first): %s",
			strings.Join(clashes, "; "))
	}

	// name -> table of the indexes that exist: a name only counts as present when it is on the table that owns it
	existing := map[string]string{}
	irows, err := ctl.Query(ctx, "SELECT lower(indexname), tablename FROM pg_indexes WHERE schemaname = 'public'")
	if err != nil {
		return err
	}
	for irows.Next() {
		var n, tbl string
		_ = irows.Scan(&n, &tbl)
		existing[n] = tbl
	}
	irows.Close()

	type task struct{ coll, sql, exec, name string }
	var tasks []task
	var results []indexResult
	present, total := 0, 0
	for _, c := range cols {
		if c.System {
			continue
		}
		for _, idx := range c.Indexes {
			total++
			rw := rewriteIndex(idx)
			nm := indexName(rw)
			if tbl, ok := existing[pgIdent(nm)]; nm != "" && ok {
				if !strings.EqualFold(tbl, c.Name) {
					return fmt.Errorf("index name %s (%s) is already used on table %s: names are database-wide on Postgres", nm, c.Name, tbl)
				}
				present++
				continue
			}
			// PocketBase executes the parsed and rebuilt statement (identifiers quoted, so a column called user works)
			parsed := dbutils.ParseIndex(rw)
			parsed.TableName = c.Name
			if !parsed.IsValid() {
				results = append(results, indexResult{Collection: c.Name, SQL: oneLine(rw), Error: "invalid CREATE INDEX expression"})
				continue
			}
			tasks = append(tasks, task{c.Name, rw, parsed.Build(), nm})
		}
	}
	fmt.Printf("indexes: %d to create, %d already present (auto-created for auth collections or from an earlier run)\n", len(tasks), present)

	var mu sync.Mutex
	created := map[string][]string{}
	var wg sync.WaitGroup
	ch := make(chan task)
	workers := max(1, o.idxWorkers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := o.pgConn(ctx, o.dataDB)
			if err != nil {
				mu.Lock()
				results = append(results, indexResult{Error: err.Error()})
				mu.Unlock()
				for range ch {
				}
				return
			}
			defer conn.Close(ctx)
			_, _ = conn.Exec(ctx, "SET maintenance_work_mem = '"+o.maintMem+"'")
			_, _ = conn.Exec(ctx, "SET max_parallel_maintenance_workers = 4")
			_, _ = conn.Exec(ctx, "SET synchronous_commit = off")
			for t := range ch {
				_, err := conn.Exec(ctx, t.exec)
				mu.Lock()
				if err != nil {
					results = append(results, indexResult{Collection: t.coll, SQL: oneLine(t.sql), Error: err.Error()})
				} else {
					created[t.coll] = append(created[t.coll], t.sql)
				}
				mu.Unlock()
			}
		}()
	}
	// biggest tables first: their builds are the long ones
	sizes := map[string]int64{}
	for _, t := range tasks {
		if _, ok := sizes[t.coll]; !ok {
			var n int64
			_ = src.QueryRowContext(ctx, "SELECT count(*) FROM "+qlite(t.coll)).Scan(&n)
			sizes[t.coll] = n
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return sizes[tasks[i].coll] > sizes[tasks[j].coll] })
	for _, t := range tasks {
		ch <- t
	}
	close(ch)
	wg.Wait()

	// record the new indexes in the collections' stored lists
	for coll, list := range created {
		var cur string
		if err := ctl.QueryRow(ctx, "SELECT indexes::text FROM _collections WHERE name = $1", coll).Scan(&cur); err != nil {
			return fmt.Errorf("read indexes of %s: %w", coll, err)
		}
		var have []string
		_ = json.Unmarshal([]byte(cur), &have)
		have = append(have, list...)
		b, _ := json.Marshal(have)
		if _, err := ctl.Exec(ctx, "UPDATE _collections SET indexes = $2::text::jsonb WHERE name = $1", coll, string(b)); err != nil {
			return fmt.Errorf("store indexes of %s: %w", coll, err)
		}
	}
	nCreated := 0
	for _, l := range created {
		nCreated += len(l)
	}
	fmt.Printf("indexes: %d of %d created (%d sessions), %d already present\n", nCreated, total, workers, present)
	for _, r := range results {
		fmt.Printf("  FAIL %s: %s -> %s\n", r.Collection, truncate(r.SQL, 110), truncate(r.Error, 200))
	}
	if _, err := ctl.Exec(ctx, "ANALYZE"); err != nil {
		return err
	}
	fmt.Println("indexes: ANALYZE done")
	if o.report != "" {
		_ = os.WriteFile(o.report, []byte(jsonOf(map[string]any{"created": nCreated, "total": total, "failed": results})), 0o644)
	}
	if len(results) > 0 {
		return fmt.Errorf("%d index definitions could not be created", len(results))
	}
	return nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

var reIndexName = regexp.MustCompile(`(?is)CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?[\x60"\[]?([^\s\x60"\]\(]+)`)

func indexName(sqlText string) string {
	if m := reIndexName.FindStringSubmatch(sqlText); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

func hasIndexNamed(list []string, name string) bool {
	if name == "" {
		return false
	}
	for _, i := range list {
		if indexName(i) == name {
			return true
		}
	}
	return false
}

// pgIdent applies PostgreSQL's 63 byte identifier limit (longer index names are silently truncated by the server).
func pgIdent(n string) string {
	if len(n) > 63 {
		return n[:63]
	}
	return n
}

// truncatedNameClashes lists the groups of distinct index names (case-insensitively) that share their first 63 bytes.
func truncatedNameClashes(cols []sourceCollection) []string {
	groups := map[string]map[string]bool{}
	for _, c := range cols {
		if c.System {
			continue
		}
		for _, idx := range c.Indexes {
			nm := indexName(rewriteIndex(idx))
			if nm == "" {
				continue
			}
			short := strings.ToLower(pgIdent(nm))
			if groups[short] == nil {
				groups[short] = map[string]bool{}
			}
			groups[short][strings.ToLower(nm)] = true
		}
	}
	var out []string
	for short, names := range groups {
		if len(names) > 1 {
			var list []string
			for n := range names {
				list = append(list, n)
			}
			sort.Strings(list)
			out = append(out, short+" <- "+strings.Join(list, ", "))
		}
	}
	sort.Strings(out)
	return out
}
