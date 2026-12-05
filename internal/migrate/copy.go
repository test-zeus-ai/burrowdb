package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type tableResult struct {
	Table       string  `json:"table"`
	Rows        int64   `json:"rows"`
	Seconds     float64 `json:"seconds"`
	Ranges      int     `json:"ranges"`
	Conversions stats   `json:"conversions,omitempty"`
	Err         string  `json:"error,omitempty"`
	Skipped     bool    `json:"skipped,omitempty"`
}

const stateTable = "_burrow_migrate_state"

// keyRange is a half-open key interval (Lo, Hi] of one table; Hi == "" means unbounded.
type keyRange struct {
	Table  string
	Idx    int
	Lo, Hi string
}

func (r keyRange) stateKey() string { return fmt.Sprintf("%s#%d", r.Table, r.Idx) }

const metaTable = "_burrow_migrate_meta"

// resolveFallbackTime settles the timestamp that fills an empty required date when -empty-autodate=updated finds the row's
// updated empty too. It must be the same in every copy run (a resume included) and in verify, so the first run stores it
// next to the copy state and later runs and verify use the stored one. save is true for copy, which records it.
func resolveFallbackTime(ctx context.Context, c *pgx.Conn, save bool) error {
	if emptyAutodate != "updated" {
		return nil
	}
	if _, err := c.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+metaTable+` (k text PRIMARY KEY, v text NOT NULL)`); err != nil {
		return err
	}
	var stored string
	err := c.QueryRow(ctx, `SELECT v FROM `+metaTable+` WHERE k = 'fallback_time'`).Scan(&stored)
	switch {
	case err == nil:
		t, perr := time.Parse(time.RFC3339Nano, stored)
		if perr != nil {
			return fmt.Errorf("stored fallback time %q: %w", stored, perr)
		}
		t = t.UTC().Truncate(time.Millisecond)
		if !fallbackTime.IsZero() && !fallbackTime.Equal(t) {
			return fmt.Errorf("-fallback-time %s differs from the %s this copy started with: every run and verify must use the same value",
				fallbackTime.Format(time.RFC3339Nano), t.Format(time.RFC3339Nano))
		}
		fallbackTime = t
		return nil
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	if fallbackTime.IsZero() {
		return fmt.Errorf("-fallback-time is required with -empty-autodate=updated (an RFC3339 timestamp, the same for copy and verify): " +
			"a default taken at process start would differ between runs")
	}
	if !save {
		return fmt.Errorf("no fallback time is stored with the copy, pass -fallback-time (the value the copy used)")
	}
	_, err = c.Exec(ctx, `INSERT INTO `+metaTable+` (k, v) VALUES ('fallback_time', $1) ON CONFLICT (k) DO NOTHING`, fallbackTime.Format(time.RFC3339Nano))
	return err
}

func ensureState(ctx context.Context, c *pgx.Conn) error {
	_, err := c.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+stateTable+` (
		tbl text PRIMARY KEY, src_table text NOT NULL, idx int NOT NULL, lo text NOT NULL DEFAULT '', hi text NOT NULL DEFAULT '',
		last_key text NOT NULL DEFAULT '', rows bigint NOT NULL DEFAULT 0, done boolean NOT NULL DEFAULT false)`)
	return err
}

// copyTables lists the source tables to copy (everything except _collections, which the schema step owns).
func copyTables(ctx context.Context, src *sql.DB) ([]string, error) {
	all, err := sqliteTables(ctx, src)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range all {
		if t != "_collections" {
			out = append(out, t)
		}
	}
	return out, nil
}

// maxBatchBytes caps the memory of one batch: rows with large JSON (run metadata of a few hundred KB) times -parallel streams
// would otherwise be tens of GB in flight at the default of 10,000 rows per batch.
var maxBatchBytes = 64 << 20

// scanKey is the column a table is read in order of. PocketBase tables are rowid tables with random 15-character ids, so
// walking them in id order is one random b-tree lookup per row: at tens of GB that is bound by random I/O. Reading by
// _rowid_ walks the table in physical order; the id stays the conflict key on Postgres. A table without a rowid (WITHOUT
// ROWID) is read by its key.
func scanKey(ctx context.Context, src *sql.DB, table, key string) string {
	var one any
	err := src.QueryRowContext(ctx, "SELECT _rowid_ FROM "+qlite(table)+" LIMIT 1").Scan(&one)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return "_rowid_"
	}
	return key
}

// scanArg is a range bound as the SQL parameter the scan column compares with.
func scanArg(col, bound string) any {
	if col != "_rowid_" {
		return bound
	}
	if bound == "" {
		return int64(math.MinInt64)
	}
	n, err := strconv.ParseInt(bound, 10, 64)
	if err != nil {
		return bound
	}
	return n
}

func rowBytes(raw []any) int {
	n := 0
	for _, v := range raw {
		switch x := v.(type) {
		case string:
			n += len(x)
		case []byte:
			n += len(x)
		default:
			n += 8
		}
	}
	return n
}

// splitKeys returns the boundaries that cut the table into n ranges of about equal row count.
func splitKeys(ctx context.Context, src *sql.DB, table, key string, rows int64, n int) ([]string, error) {
	var bounds []string
	for i := 1; i < n; i++ {
		var k string
		err := src.QueryRowContext(ctx, "SELECT "+qlite(key)+" FROM "+qlite(table)+" ORDER BY "+qlite(key)+" LIMIT 1 OFFSET ?", rows*int64(i)/int64(n)).Scan(&k)
		if err != nil {
			return nil, err
		}
		bounds = append(bounds, k)
	}
	return bounds, nil
}

func partsFor(rows int64, o *options) int {
	if rows <= int64(o.splitRows) || o.parallel < 2 {
		return 1
	}
	n := int((rows + int64(o.splitRows) - 1) / int64(o.splitRows))
	if n > o.parallel*2 {
		n = o.parallel * 2
	}
	return n
}

// planRanges returns the ranges of every table. Ranges persisted by an earlier run win, so a resumed copy never uses a
// different split than the run it continues.
func planRanges(ctx context.Context, o *options, src *sql.DB, ctl *pgx.Conn, tables []string, sizes map[string]int64) ([]keyRange, error) {
	var out []keyRange
	for _, t := range tables {
		rows, err := ctl.Query(ctx, "SELECT idx, lo, hi FROM "+stateTable+" WHERE src_table = $1 ORDER BY idx", t)
		if err != nil {
			return nil, err
		}
		var have []keyRange
		for rows.Next() {
			r := keyRange{Table: t}
			if err := rows.Scan(&r.Idx, &r.Lo, &r.Hi); err != nil {
				rows.Close()
				return nil, err
			}
			have = append(have, r)
		}
		rows.Close()
		if len(have) > 0 {
			out = append(out, have...)
			continue
		}
		n := partsFor(sizes[t], o)
		var bounds []string
		if n > 1 {
			if bounds, err = splitKeys(ctx, src, t, scanKey(ctx, src, t, keyColumn(t, nil)), sizes[t], n); err != nil {
				return nil, err
			}
		}
		for i := 0; i < n; i++ {
			r := keyRange{Table: t, Idx: i}
			if i > 0 {
				r.Lo = bounds[i-1]
			}
			if i < n-1 {
				r.Hi = bounds[i]
			}
			if _, err := ctl.Exec(ctx, "INSERT INTO "+stateTable+" (tbl, src_table, idx, lo, hi, last_key) VALUES ($1,$2,$3,$4,$5,$4) ON CONFLICT DO NOTHING", r.stateKey(), t, i, r.Lo, r.Hi); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

func cmdCopy(o *options) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	src.SetMaxOpenConns(o.parallel + 2)
	tables, err := copyTables(ctx, src)
	if err != nil {
		return err
	}
	ctl, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return err
	}
	defer ctl.Close(ctx)
	if err := ensureState(ctx, ctl); err != nil {
		return err
	}
	if err := resolveFallbackTime(ctx, ctl, true); err != nil {
		return err
	}

	sizes := map[string]int64{}
	for _, t := range tables {
		var n int64
		_ = src.QueryRowContext(ctx, "SELECT count(*) FROM "+qlite(t)).Scan(&n)
		sizes[t] = n
	}
	// a fresh table must be empty (except the tables whose default rows the schema step created)
	for _, t := range tables {
		var have int
		if err := ctl.QueryRow(ctx, "SELECT count(*) FROM "+stateTable+" WHERE src_table = $1", t).Scan(&have); err != nil {
			return err
		}
		if have == 0 && !isUpsertTable(t) {
			var any bool
			if err := ctl.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+qident(t)+")").Scan(&any); err != nil {
				return fmt.Errorf("target table %s: %w (schema step incomplete?)", t, err)
			}
			if any {
				return fmt.Errorf("target table %s is not empty and has no copy state; refusing to mix data (use an empty target, or re-run copy after an interrupted run: it continues from its saved state)", t)
			}
		}
	}
	ranges, err := planRanges(ctx, o, src, ctl, tables, sizes)
	if err != nil {
		return err
	}
	// biggest ranges first so the long streams start early
	sort.SliceStable(ranges, func(i, j int) bool {
		si, sj := sizes[ranges[i].Table]/int64(max(1, countRanges(ranges, ranges[i].Table))), sizes[ranges[j].Table]/int64(max(1, countRanges(ranges, ranges[j].Table)))
		return si > sj
	})

	start := time.Now()
	type rres struct {
		r       keyRange
		rows    int64
		secs    float64
		conv    stats
		err     string
		skipped bool
	}
	results := make([]rres, len(ranges))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, o.parallel))
	var mu sync.Mutex
	for i, r := range ranges {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, r keyRange) {
			defer wg.Done()
			defer func() { <-sem }()
			t0 := time.Now()
			conv := stats{}
			rows, skipped, err := copyRange(ctx, o, src, r, conv)
			rr := rres{r: r, rows: rows, secs: time.Since(t0).Seconds(), conv: conv, skipped: skipped}
			if err != nil {
				rr.err = err.Error()
			}
			results[i] = rr
			mu.Lock()
			st := "ok"
			if rr.err != "" {
				st = "ERROR " + rr.err
			} else if skipped {
				st = "skipped (done)"
			}
			if sizes[r.Table] >= int64(o.splitRows) || rr.err != "" {
				fmt.Printf("  %-40s #%-2d %9d rows %7.1fs  %s\n", r.Table, r.Idx, rows, rr.secs, st)
			}
			mu.Unlock()
		}(i, r)
	}
	wg.Wait()

	per := map[string]*tableResult{}
	failed := 0
	conv := stats{}
	for _, rr := range results {
		tr := per[rr.r.Table]
		if tr == nil {
			tr = &tableResult{Table: rr.r.Table, Conversions: stats{}}
			per[rr.r.Table] = tr
		}
		tr.Rows += rr.rows
		tr.Ranges++
		if rr.secs > tr.Seconds {
			tr.Seconds = rr.secs
		}
		if rr.err != "" {
			tr.Err = rr.err
		}
		for k, v := range rr.conv {
			tr.Conversions[k] += v
			conv[k] += v
		}
	}
	var total int64
	var list []tableResult
	for _, t := range tables {
		tr := per[t]
		if tr == nil {
			continue
		}
		total += tr.Rows
		if tr.Err != "" {
			failed++
		}
		list = append(list, *tr)
	}
	el := time.Since(start)
	fmt.Printf("copy: %d tables in %d ranges, %d rows copied in %s (%.0f rows/s), %d failed\n", len(tables), len(ranges), total, el.Round(time.Millisecond), float64(total)/el.Seconds(), failed)
	if n := affectedCount(""); n > 0 {
		fmt.Printf("rows whose empty NOT NULL date was filled (policy %s): %d (ids are in the report)\n", emptyAutodate, n)
	}
	if n := affectedCount(reasonJSONNul); n > 0 {
		fmt.Printf("values with a NUL in JSON, written with U+FFFD (-json-nul=%s): %d (table, column and id are in the report and listed below)\n", jsonNul, n)
		listAffected(reasonJSONNul)
	}
	if n := affectedCount(reasonGoTimeText); n > 0 {
		fmt.Printf("dates stored as Go time.String(), parsed: %d (listed below and in the report)\n", n)
		listAffected(reasonGoTimeText)
	}
	if len(conv) > 0 {
		fmt.Println("conversions that changed a value:")
		for _, k := range sortedKeys(conv) {
			fmt.Printf("  %-70s %d\n", k, conv[k])
		}
	}
	if o.report != "" {
		_ = writeReport(o.report, []byte(jsonOf(map[string]any{"seconds": el.Seconds(), "rows": total, "failed": failed, "ranges": len(ranges), "tables": list, "conversions": conv, "empty_autodate_policy": emptyAutodate, "fallback_time": fallbackTime, "affected_rows": affectedRows})))
	}
	if failed > 0 {
		return fmt.Errorf("%d tables failed; fix the cause and re-run copy (it continues)", failed)
	}
	if bad := unallowedConversions(conv); len(bad) > 0 {
		return fmt.Errorf("conversions replaced values with a default or NULL and are not allow-listed (-allow-conversion table.column[:reason] once each has been looked at): %s",
			strings.Join(bad, "; "))
	}
	return nil
}

func countRanges(rs []keyRange, table string) int {
	n := 0
	for _, r := range rs {
		if r.Table == table {
			n++
		}
	}
	return n
}

// copyRange copies one key range of one table. Every batch is one transaction that also advances the range's resume key,
// so a crash or a failed batch leaves the target and the state consistent and a re-run continues after the last batch.
func copyRange(ctx context.Context, o *options, src *sql.DB, rg keyRange, conv stats) (copied int64, skipped bool, err error) {
	table := rg.Table
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return 0, false, err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "SET synchronous_commit = off"); err != nil { // bulk load: a crash is handled by -resume
		return 0, false, err
	}
	pcols, err := pgColumns(ctx, conn, table)
	if err != nil {
		return 0, false, err
	}
	if len(pcols) == 0 {
		return 0, false, fmt.Errorf("table %s does not exist on the target (schema step incomplete?)", table)
	}
	byName := map[string]pgCol{}
	for _, c := range pcols {
		byName[c.Name] = c
	}
	scols, err := sqliteColumns(ctx, src, table)
	if err != nil {
		return 0, false, err
	}
	var cols []pgCol
	for _, n := range scols {
		c, ok := byName[n]
		if !ok {
			return 0, false, fmt.Errorf("source column %s.%s has no target column", table, n)
		}
		cols = append(cols, c)
	}
	key := keyColumn(table, pcols)
	keyIdx := -1
	for i, c := range cols {
		if c.Name == key {
			keyIdx = i
		}
	}
	if keyIdx < 0 {
		return 0, false, fmt.Errorf("%s has no %s column", table, key)
	}

	var last string
	var done bool
	if err := conn.QueryRow(ctx, "SELECT last_key, done FROM "+stateTable+" WHERE tbl = $1", rg.stateKey()).Scan(&last, &done); err != nil {
		return 0, false, fmt.Errorf("state of %s: %w", rg.stateKey(), err)
	}
	if done {
		return 0, true, nil
	}

	colNames := make([]string, len(cols))
	quoted := make([]string, len(cols))
	for i, c := range cols {
		colNames[i] = c.Name
		quoted[i] = qident(c.Name)
	}
	scan := scanKey(ctx, src, table, key)
	colList := joinMap(cols, func(c pgCol) string { return qlite(c.Name) })
	if scan == "_rowid_" {
		colList = "_rowid_, " + colList
	}
	sel := "SELECT " + colList + " FROM " + qlite(table) + " WHERE " + scanIdent(scan) + " > ?"
	if rg.Hi != "" {
		sel += " AND " + scanIdent(scan) + " <= ?"
	}
	sel += " ORDER BY " + scanIdent(scan) + " LIMIT ?"

	upsert := isUpsertTable(table)
	conflict := " ON CONFLICT (" + qident(key) + ") DO NOTHING"
	if upsert {
		var sets []string
		for _, c := range cols {
			if c.Name != key {
				sets = append(sets, qident(c.Name)+" = EXCLUDED."+qident(c.Name))
			}
		}
		if len(sets) > 0 {
			conflict = " ON CONFLICT (" + qident(key) + ") DO UPDATE SET " + strings.Join(sets, ", ")
		}
	}

	for {
		args := []any{scanArg(scan, last)}
		if rg.Hi != "" {
			args = append(args, scanArg(scan, rg.Hi))
		}
		args = append(args, o.batch)
		rows, err := src.QueryContext(ctx, sel, args...)
		if err != nil {
			return copied, false, err
		}
		var batch [][]any
		var batchKey string
		var batchBytes int
		capped := false
		for rows.Next() {
			raw := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			var rowid int64
			dest := ptrs
			if scan == "_rowid_" {
				dest = append([]any{&rowid}, ptrs...)
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return copied, false, err
			}
			row, err := convertRow(table, cols, raw, conv, o.strict)
			if err != nil {
				rows.Close()
				return copied, false, fmt.Errorf("row %v: %w", raw[keyIdx], err)
			}
			batch = append(batch, row)
			switch {
			case scan == "_rowid_":
				batchKey = strconv.FormatInt(rowid, 10)
			default:
				if s, ok := raw[keyIdx].(string); ok {
					batchKey = s
				} else {
					batchKey = fmt.Sprint(raw[keyIdx])
				}
			}
			if batchBytes += rowBytes(raw); batchBytes >= maxBatchBytes {
				capped = true
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return copied, false, err
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		if err := insertBatch(ctx, conn, table, rg.stateKey(), colNames, quoted, batch, conflict, batchKey, upsert); err != nil {
			return copied, false, fmt.Errorf("batch ending at %s: %w", batchKey, err)
		}
		last = batchKey
		copied += int64(len(batch))
		if len(batch) < o.batch && !capped {
			break
		}
	}
	if _, err := conn.Exec(ctx, "UPDATE "+stateTable+" SET done = true WHERE tbl = $1", rg.stateKey()); err != nil {
		return copied, false, err
	}
	return copied, false, nil
}

// insertBatch writes one batch and advances the resume key in the same transaction. Tables that start empty are loaded
// with COPY straight into the target (no staging table, no conflict handling: the state row makes the batch atomic);
// the tables that already hold default rows (_params, _migrations) go through a staging table and an upsert.
func insertBatch(ctx context.Context, conn *pgx.Conn, table, stateKey string, names, quoted []string, batch [][]any, conflict, lastKey string, upsert bool) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if upsert {
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE _stage (LIKE "+qident(table)+" INCLUDING DEFAULTS) ON COMMIT DROP"); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"_stage"}, names, pgx.CopyFromRows(batch)); err != nil {
			return fmt.Errorf("copy: %w", err)
		}
		list := strings.Join(quoted, ", ")
		if _, err := tx.Exec(ctx, "INSERT INTO "+qident(table)+" ("+list+") SELECT "+list+" FROM _stage"+conflict); err != nil {
			return fmt.Errorf("insert: %w", err)
		}
	} else if _, err := tx.CopyFrom(ctx, pgx.Identifier{table}, names, pgx.CopyFromRows(batch)); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	if _, err := tx.Exec(ctx, "UPDATE "+stateTable+" SET last_key = $2, rows = rows + $3 WHERE tbl = $1", stateKey, lastKey, len(batch)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func joinMap[T any](in []T, f func(T) string) string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return strings.Join(out, ", ")
}

// listAffected prints the table, column and id of every logged row of one reason.
func listAffected(reason string) {
	affectedMu.Lock()
	defer affectedMu.Unlock()
	for _, r := range affectedRows {
		if r.Reason == reason {
			fmt.Printf("  %s.%s id=%s (%s)\n", r.Table, r.Column, r.ID, r.Filled)
		}
	}
}

// scanIdent quotes the scan column: _rowid_ is a keyword-like name SQLite takes unquoted, a key column is quoted.
func scanIdent(col string) string {
	if col == "_rowid_" {
		return col
	}
	return qlite(col)
}
