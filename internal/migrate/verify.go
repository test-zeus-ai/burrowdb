package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type verifyRow struct {
	Table     string `json:"table"`
	SrcRows   int64  `json:"src_rows"`
	DstRows   int64  `json:"dst_rows"`
	Src       string `json:"src_checksum"`
	Dst       string `json:"dst_checksum"`
	Sampled   bool   `json:"sampled,omitempty"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
	CheckSecs float64
}

// sumSQLite computes the canonical checksum of a SQLite table using the target's column kinds.
func sumSQLite(ctx context.Context, db *sql.DB, table string, cols []pgCol, key string, pct int, skip map[string]bool, restrict map[string]bool, rng *keyRange) (tableSum, error) {
	var ts tableSum
	names := make([]string, len(cols))
	keyIdx := -1
	for i, c := range cols {
		names[i] = qlite(c.Name)
		if c.Name == key {
			keyIdx = i
		}
	}
	q := "SELECT " + strings.Join(names, ", ") + " FROM " + qlite(table)
	var where []string
	var args []any
	if pct > 0 && pct < 100 {
		where = append(where, fmt.Sprintf("((unicode(substr(%s,-1,1))*31 + unicode(substr(%s,-2,1))) %% 100) < %d", qlite(key), qlite(key), pct))
	}
	if rng != nil {
		where = append(where, qlite(key)+" > ?")
		args = append(args, rng.Lo)
		if rng.Hi != "" {
			where = append(where, qlite(key)+" <= ?")
			args = append(args, rng.Hi)
		}
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return ts, err
	}
	defer rows.Close()
	st := stats{}
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return ts, err
		}
		k := fmt.Sprint(raw[keyIdx])
		if s, ok := raw[keyIdx].([]byte); ok {
			k = string(s)
		}
		if restrict != nil && !restrict[k] {
			continue
		}
		vals, err := convertRow(table, cols, raw, st, false)
		if err != nil {
			return ts, fmt.Errorf("row %s: %w", k, err)
		}
		ts.add(cols, k, vals, skip)
	}
	return ts, rows.Err()
}

func sumPG(ctx context.Context, conn *pgx.Conn, table string, cols []pgCol, key string, pct int, skip map[string]bool, restrict []string, rng *keyRange) (tableSum, error) {
	var ts tableSum
	q := "SELECT " + joinMap(cols, selectPG) + " FROM " + qident(table)
	var args []any
	var where []string
	if pct > 0 && pct < 100 {
		where = append(where, fmt.Sprintf("(((ascii(right(%s,1))*31 + ascii(left(right(%s,2),1))) %% 100) < %d)", qident(key), qident(key), pct))
	}
	if rng != nil {
		args = append(args, rng.Lo)
		where = append(where, fmt.Sprintf("%s > $%d", qident(key), len(args)))
		if rng.Hi != "" {
			args = append(args, rng.Hi)
			where = append(where, fmt.Sprintf("%s <= $%d", qident(key), len(args)))
		}
	}
	if restrict != nil {
		args = append(args, restrict)
		where = append(where, fmt.Sprintf("%s = ANY($%d)", qident(key), len(args)))
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return ts, err
	}
	defer rows.Close()
	keyIdx := 0
	for i, c := range cols {
		if c.Name == key {
			keyIdx = i
		}
	}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return ts, err
		}
		ts.add(cols, fmt.Sprint(vals[keyIdx]), vals, skip)
	}
	return ts, rows.Err()
}

// commonColumns returns the target columns that also exist in the source, in target order.
func commonColumns(ctx context.Context, src *sql.DB, conn *pgx.Conn, table string) ([]pgCol, []string, error) {
	pcols, err := pgColumns(ctx, conn, table)
	if err != nil {
		return nil, nil, err
	}
	scols, err := sqliteColumns(ctx, src, table)
	if err != nil {
		return nil, nil, err
	}
	in := map[string]bool{}
	for _, n := range scols {
		in[n] = true
	}
	var out []pgCol
	var missing []string
	have := map[string]bool{}
	for _, c := range pcols {
		have[c.Name] = true
		if in[c.Name] {
			out = append(out, c)
		}
	}
	for _, n := range scols {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	return out, missing, nil
}

func cmdVerify(o *options, fullMax, pct int, orphans bool) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	tables, err := copyTables(ctx, src)
	if err != nil {
		return err
	}
	if emptyAutodate == "updated" {
		meta, err := o.pgConn(ctx, o.dataDB)
		if err != nil {
			return err
		}
		err = resolveFallbackTime(ctx, meta, false)
		meta.Close(ctx)
		if err != nil {
			return err
		}
	}
	start := time.Now()
	results := make([]verifyRow, len(tables))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, o.parallel))
	for i, t := range tables {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, t string) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = verifyTable(ctx, o, src, t, fullMax, pct)
		}(i, t)
	}
	wg.Wait()

	bad := 0
	var srcTotal, dstTotal int64
	for _, r := range results {
		srcTotal += r.SrcRows
		dstTotal += r.DstRows
		if !r.OK {
			bad++
			fmt.Printf("  MISMATCH %-40s src %s | dst %s %s\n", r.Table, r.Src, r.Dst, r.Detail)
		}
	}
	fmt.Printf("verify: %d tables, %d source rows, %d target rows, %d tables with a mismatch (counts + canonical checksums), %s\n",
		len(tables), srcTotal, dstTotal, bad, time.Since(start).Round(time.Millisecond))
	sampledN := 0
	for _, r := range results {
		if r.Sampled {
			sampledN++
		}
	}
	if sampledN > 0 {
		fmt.Printf("verify: %d large tables were checksummed on a %d%% key sample\n", sampledN, pct)
	}

	collBad, err := verifyCollections(ctx, o, src)
	if err != nil {
		return err
	}
	idxBad, err := verifyIndexes(ctx, o, src)
	if err != nil {
		return err
	}
	collBad += idxBad
	var orphanBad int
	var orphanRows []orphanRow
	if orphans {
		orphanRows, orphanBad, err = verifyOrphans(ctx, o, src)
		if err != nil {
			return err
		}
	}
	if o.report != "" {
		_ = writeReport(o.report, []byte(jsonOf(map[string]any{"tables": results, "collection_mismatches": collBad, "orphans": orphanRows})))
	}
	if bad > 0 || collBad > 0 || orphanBad > 0 {
		return fmt.Errorf("verification failed: %d table mismatches, %d collection definition mismatches, %d orphan-count mismatches", bad, collBad, orphanBad)
	}
	fmt.Println("verify: PASS")
	return nil
}

func verifyTable(ctx context.Context, o *options, src *sql.DB, table string, fullMax, pct int) (r verifyRow) {
	r.Table = table
	t0 := time.Now()
	defer func() { r.CheckSecs = time.Since(t0).Seconds() }()
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		r.Detail = err.Error()
		return
	}
	defer conn.Close(ctx)
	cols, missing, err := commonColumns(ctx, src, conn, table)
	if err != nil {
		r.Detail = err.Error()
		return
	}
	if len(missing) > 0 {
		r.Detail = "source columns without target: " + strings.Join(missing, ",")
		return
	}
	key := keyColumn(table, cols)
	_ = src.QueryRowContext(ctx, "SELECT count(*) FROM "+qlite(table)).Scan(&r.SrcRows)
	_ = conn.QueryRow(ctx, "SELECT count(*) FROM "+qident(table)).Scan(&r.DstRows)
	samplePct := 0
	if r.SrcRows > int64(fullMax) {
		samplePct = pct
		r.Sampled = true
	}
	var restrictSet map[string]bool
	var restrictList []string
	if isUpsertTable(table) { // target keeps its own default rows; compare only the keys the source has
		restrictSet = map[string]bool{}
		rows, err := src.QueryContext(ctx, "SELECT "+qlite(key)+" FROM "+qlite(table))
		if err != nil {
			r.Detail = err.Error()
			return
		}
		for rows.Next() {
			var k string
			_ = rows.Scan(&k)
			restrictSet[k] = true
			restrictList = append(restrictList, k)
		}
		rows.Close()
		var n int64
		_ = conn.QueryRow(ctx, "SELECT count(*) FROM "+qident(table)+" WHERE "+qident(key)+" = ANY($1)", restrictList).Scan(&n)
		r.DstRows = n
	}
	// big tables checked in full are cut into key ranges and summed in parallel (the checksum is order independent)
	var ranges []*keyRange
	if samplePct == 0 && r.SrcRows > int64(o.splitRows) && o.parallel > 1 {
		n := partsFor(r.SrcRows, o)
		bounds, err := splitKeys(ctx, src, table, key, r.SrcRows, n)
		if err != nil {
			r.Detail = err.Error()
			return
		}
		for i := 0; i < n; i++ {
			rg := &keyRange{Table: table, Idx: i}
			if i > 0 {
				rg.Lo = bounds[i-1]
			}
			if i < n-1 {
				rg.Hi = bounds[i]
			}
			ranges = append(ranges, rg)
		}
	} else {
		ranges = []*keyRange{nil}
	}
	var ss, ds tableSum
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for _, rg := range ranges {
		wg.Add(1)
		go func(rg *keyRange) {
			defer wg.Done()
			a, err := sumSQLite(ctx, src, table, cols, key, samplePct, nil, restrictSet, rg)
			if err != nil {
				mu.Lock()
				firstErr = fmt.Errorf("source: %w", err)
				mu.Unlock()
				return
			}
			c2, err := o.pgConn(ctx, o.dataDB)
			if err != nil {
				mu.Lock()
				firstErr = err
				mu.Unlock()
				return
			}
			defer c2.Close(ctx)
			b, err := sumPG(ctx, c2, table, cols, key, samplePct, nil, restrictList, rg)
			if err != nil {
				mu.Lock()
				firstErr = fmt.Errorf("target: %w", err)
				mu.Unlock()
				return
			}
			mu.Lock()
			ss.Rows += a.Rows
			ss.Sum += a.Sum
			ss.Xor ^= a.Xor
			ds.Rows += b.Rows
			ds.Sum += b.Sum
			ds.Xor ^= b.Xor
			mu.Unlock()
		}(rg)
	}
	wg.Wait()
	if firstErr != nil {
		r.Detail = firstErr.Error()
		return
	}
	r.Src, r.Dst = ss.String(), ds.String()
	r.OK = r.SrcRows == r.DstRows && ss == ds
	return
}

// verifyCollections compares the collection definitions (type, system flag, rules, field names and types).
func verifyCollections(ctx context.Context, o *options, src *sql.DB) (int, error) {
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)
	type def struct {
		Type   string
		System bool
		Rules  [5]string
		Fields []string
	}
	load := func(rows interface {
		Next() bool
		Err() error
	}, scan func() (string, def, error)) (map[string]def, error) {
		out := map[string]def{}
		for rows.Next() {
			n, d, err := scan()
			if err != nil {
				return nil, err
			}
			out[n] = d
		}
		return out, rows.Err()
	}
	fieldSig := func(raw string) []string {
		var fs []map[string]any
		_ = json.Unmarshal([]byte(raw), &fs)
		var out []string
		for _, f := range fs {
			out = append(out, fmt.Sprintf("%v:%v:%v:%v", f["name"], f["type"], f["required"], f["maxSelect"]))
		}
		sort.Strings(out)
		return out
	}
	srows, err := src.QueryContext(ctx, "SELECT name, type, system, fields, coalesce(listRule,'<nil>'), coalesce(viewRule,'<nil>'), coalesce(createRule,'<nil>'), coalesce(updateRule,'<nil>'), coalesce(deleteRule,'<nil>') FROM _collections")
	if err != nil {
		return 0, err
	}
	defer srows.Close()
	sdefs, err := load(srows, func() (string, def, error) {
		var n, t, fields string
		var sys int64
		var d def
		err := srows.Scan(&n, &t, &sys, &fields, &d.Rules[0], &d.Rules[1], &d.Rules[2], &d.Rules[3], &d.Rules[4])
		d.Type, d.System, d.Fields = t, sys != 0, fieldSig(fields)
		return n, d, err
	})
	if err != nil {
		return 0, err
	}
	prows, err := conn.Query(ctx, "SELECT name, type, system, fields::text, coalesce(\"listRule\",'<nil>'), coalesce(\"viewRule\",'<nil>'), coalesce(\"createRule\",'<nil>'), coalesce(\"updateRule\",'<nil>'), coalesce(\"deleteRule\",'<nil>') FROM _collections")
	if err != nil {
		return 0, err
	}
	defer prows.Close()
	pdefs, err := load(prows, func() (string, def, error) {
		var n, t, fields string
		var sys bool
		var d def
		err := prows.Scan(&n, &t, &sys, &fields, &d.Rules[0], &d.Rules[1], &d.Rules[2], &d.Rules[3], &d.Rules[4])
		d.Type, d.System, d.Fields = t, sys, fieldSig(fields)
		return n, d, err
	})
	if err != nil {
		return 0, err
	}
	bad := 0
	for n, s := range sdefs {
		p, ok := pdefs[n]
		switch {
		case !ok:
			fmt.Printf("  collection %s missing on the target\n", n)
			bad++
		case fmt.Sprint(s) != fmt.Sprint(p):
			fmt.Printf("  collection %s differs: source %v | target %v\n", n, s, p)
			bad++
		}
	}
	fmt.Printf("verify: %d collection definitions compared (type, system, rules, field names/types/required/maxSelect), %d differ\n", len(sdefs), bad)
	return bad, nil
}

type orphanRow struct {
	Table, Field, Target string
	Src, Dst             int64
}

// verifyOrphans counts relation values that point at a missing record, on both engines; the counts must match
// (the source has no foreign keys, so it can contain orphans; the migration must neither create nor drop any).
func verifyOrphans(ctx context.Context, o *options, src *sql.DB) ([]orphanRow, int, error) {
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close(ctx)
	srows, err := src.QueryContext(ctx, "SELECT id, name, fields FROM _collections")
	if err != nil {
		return nil, 0, err
	}
	type coll struct {
		id, name, fields string
	}
	var colls []coll
	byID := map[string]string{}
	for srows.Next() {
		var c coll
		_ = srows.Scan(&c.id, &c.name, &c.fields)
		colls = append(colls, c)
		byID[c.id] = c.name
	}
	srows.Close()
	type job struct{ table, field, target, sq, pq string }
	var jobs []job
	for _, c := range colls {
		var fs []map[string]any
		if err := json.Unmarshal([]byte(c.fields), &fs); err != nil {
			continue
		}
		pcols, err := pgColumns(ctx, conn, c.name)
		if err != nil {
			return nil, 0, err
		}
		kinds := map[string]string{}
		for _, pc := range pcols {
			kinds[pc.Name] = pc.Kind
		}
		for _, f := range fs {
			if f["type"] != "relation" {
				continue
			}
			name, _ := f["name"].(string)
			tid, _ := f["collectionId"].(string)
			target, ok := byID[tid]
			if !ok || kinds[name] == "" {
				continue
			}
			j := job{table: c.name, field: name, target: target}
			if kinds[name] == "json" {
				j.sq = fmt.Sprintf("SELECT count(*) FROM %s, json_each(CASE WHEN json_valid(%s) THEN %s ELSE '[]' END) je WHERE NOT EXISTS (SELECT 1 FROM %s t WHERE t.id = je.value)", qlite(c.name), qlite(name), qlite(name), qlite(target))
				j.pq = fmt.Sprintf("SELECT count(*) FROM %s, jsonb_array_elements_text(CASE WHEN jsonb_typeof(%s) = 'array' THEN %s ELSE '[]'::jsonb END) v WHERE NOT EXISTS (SELECT 1 FROM %s t WHERE t.id = v)", qident(c.name), qident(name), qident(name), qident(target))
			} else {
				j.sq = fmt.Sprintf("SELECT count(*) FROM %s WHERE %s <> '' AND NOT EXISTS (SELECT 1 FROM %s t WHERE t.id = %s.%s)", qlite(c.name), qlite(name), qlite(target), qlite(c.name), qlite(name))
				j.pq = fmt.Sprintf("SELECT count(*) FROM %s WHERE %s <> '' AND NOT EXISTS (SELECT 1 FROM %s t WHERE t.id = %s.%s)", qident(c.name), qident(name), qident(target), qident(c.name), qident(name))
			}
			jobs = append(jobs, j)
		}
	}
	var out []orphanRow
	bad := 0
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	ch := make(chan job)
	for w := 0; w < max(1, o.parallel); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pc, err := o.pgConn(ctx, o.dataDB)
			if err != nil {
				mu.Lock()
				firstErr = err
				mu.Unlock()
				for range ch {
				}
				return
			}
			defer pc.Close(ctx)
			for j := range ch {
				var a, b int64
				if err := src.QueryRowContext(ctx, j.sq).Scan(&a); err != nil {
					mu.Lock()
					firstErr = fmt.Errorf("orphans source %s.%s: %w", j.table, j.field, err)
					mu.Unlock()
					continue
				}
				if err := pc.QueryRow(ctx, j.pq).Scan(&b); err != nil {
					mu.Lock()
					firstErr = fmt.Errorf("orphans target %s.%s: %w", j.table, j.field, err)
					mu.Unlock()
					continue
				}
				mu.Lock()
				if a > 0 || b > 0 || a != b {
					out = append(out, orphanRow{j.table, j.field, j.target, a, b})
				}
				if a != b {
					bad++
					fmt.Printf("  ORPHAN COUNT MISMATCH %s.%s -> %s: source %d target %d\n", j.table, j.field, j.target, a, b)
				}
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	if firstErr != nil {
		return nil, 0, firstErr
	}
	total := int64(0)
	for _, r := range out {
		total += r.Src
	}
	fmt.Printf("verify: relation orphan check: %d fields with orphans in the source (%d orphan values), %d count mismatches\n", len(out), total, bad)
	return out, bad, nil
}

func cmdVerifySQLite(o *options, other string) error {
	ctx := context.Background()
	if other == "" {
		return fmt.Errorf("-other is required")
	}
	a, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := openSQLite(other, true)
	if err != nil {
		return err
	}
	defer b.Close()
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	ta, err := sqliteTables(ctx, a)
	if err != nil {
		return err
	}
	tb, err := sqliteTables(ctx, b)
	if err != nil {
		return err
	}
	inB := map[string]bool{}
	for _, t := range tb {
		inB[t] = true
	}
	bad := 0
	var rowsTotal int64
	for _, t := range ta {
		if !inB[t] {
			fmt.Printf("  table %s missing in %s\n", t, other)
			bad++
			continue
		}
		pcols, err := pgColumns(ctx, conn, t)
		if err != nil {
			return err
		}
		if len(pcols) == 0 { // not a PocketBase table on the target (sqlite internals etc.)
			continue
		}
		skip := map[string]bool{}
		if t == "_collections" { // index SQL is dialect specific; compared by count below
			skip["indexes"] = true
			skip["fields"] = true
			skip["options"] = true
			skip["created"] = true // regenerated when the schema is imported on Postgres
			skip["updated"] = true
		}
		var restrict map[string]bool
		if isUpsertTable(t) { // the export may carry extra rows (migrations the old build does not know)
			restrict = map[string]bool{}
			kr, kerr := a.QueryContext(ctx, "SELECT "+qlite(keyColumn(t, pcols))+" FROM "+qlite(t))
			if kerr != nil {
				return kerr
			}
			for kr.Next() {
				var k string
				_ = kr.Scan(&k)
				restrict[k] = true
			}
			kr.Close()
		}
		key := keyColumn(t, pcols)
		var cols []pgCol
		ac, _ := sqliteColumns(ctx, a, t)
		bc, _ := sqliteColumns(ctx, b, t)
		inBoth := map[string]bool{}
		for _, n := range ac {
			inBoth[n] = false
		}
		for _, n := range bc {
			if _, ok := inBoth[n]; ok {
				inBoth[n] = true
			}
		}
		for _, c := range pcols {
			if inBoth[c.Name] {
				cols = append(cols, c)
			}
		}
		sa, err := sumSQLite(ctx, a, t, cols, key, 0, skip, restrict, nil)
		if err != nil {
			return fmt.Errorf("%s (a): %w", t, err)
		}
		sb, err := sumSQLite(ctx, b, t, cols, key, 0, skip, restrict, nil)
		if err != nil {
			return fmt.Errorf("%s (b): %w", t, err)
		}
		rowsTotal += sa.Rows
		if sa != sb {
			bad++
			fmt.Printf("  MISMATCH %-40s a: %s | b: %s\n", t, sa, sb)
		}
	}
	fmt.Printf("verify-sqlite: %d tables, %d rows compared (canonical, per column), %d mismatches\n", len(ta), rowsTotal, bad)
	if bad > 0 {
		return fmt.Errorf("%d tables differ", bad)
	}
	fmt.Println("verify-sqlite: PASS")
	return nil
}

// cmdDiffCols prints the first differing canonical values per column for one table (debugging aid for verify).
func cmdDiffCols(o *options, table string, limit int) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	cols, _, err := commonColumns(ctx, src, conn, table)
	if err != nil {
		return err
	}
	key := keyColumn(table, cols)
	srcVals := map[string][]string{}
	rows, err := src.QueryContext(ctx, "SELECT "+joinMap(cols, func(c pgCol) string { return qlite(c.Name) })+" FROM "+qlite(table))
	if err != nil {
		return err
	}
	keyIdx := 0
	for i, c := range cols {
		if c.Name == key {
			keyIdx = i
		}
	}
	st := stats{}
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		_ = rows.Scan(ptrs...)
		vals, err := convertRow(table, cols, raw, st, false)
		if err != nil {
			return err
		}
		cs := make([]string, len(cols))
		for i, c := range cols {
			cs[i] = canon(c, vals[i])
		}
		srcVals[cs[keyIdx]] = cs
	}
	rows.Close()
	prows, err := conn.Query(ctx, "SELECT "+joinMap(cols, selectPG)+" FROM "+qident(table))
	if err != nil {
		return err
	}
	defer prows.Close()
	shown := 0
	perCol := map[string]int{}
	for prows.Next() {
		vals, err := prows.Values()
		if err != nil {
			return err
		}
		cs := make([]string, len(cols))
		for i, c := range cols {
			cs[i] = canon(c, vals[i])
		}
		s := srcVals[cs[keyIdx]]
		for i, c := range cols {
			if s == nil || s[i] != cs[i] {
				perCol[c.Name]++
				if shown < limit {
					shown++
					sv := "<missing row>"
					if s != nil {
						sv = s[i]
					}
					fmt.Printf("  %s %s (%s):\n    src %s\n    dst %s\n", cs[keyIdx], c.Name, c.Kind, truncate(sv, 160), truncate(cs[i], 160))
				}
			}
		}
	}
	fmt.Println("differing values per column:", perCol)
	return nil
}

// selectPG reads jsonb as text so that a JSON string value is not confused with raw JSON text after decoding.
func selectPG(c pgCol) string {
	if c.Kind == "json" {
		return qident(c.Name) + "::text"
	}
	return qident(c.Name)
}

// verifyIndexes checks that every index in a collection's stored list exists physically on its table, and that the source
// collection's index names are all present (the physical index set and the stored list must agree, otherwise PocketBase
// would try to create or drop indexes the next time it saves the collection).
func verifyIndexes(ctx context.Context, o *options, src *sql.DB) (int, error) {
	conn, err := o.pgConn(ctx, o.dataDB)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)
	phys := map[string]map[string]bool{}
	physDef := map[string]map[string]string{}
	rows, err := conn.Query(ctx, "SELECT tablename, lower(indexname), indexdef FROM pg_indexes WHERE schemaname = 'public'")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var t, n, def string
		_ = rows.Scan(&t, &n, &def)
		if phys[t] == nil {
			phys[t] = map[string]bool{}
			physDef[t] = map[string]string{}
		}
		phys[t][n] = true
		physDef[t][n] = def
	}
	rows.Close()
	stored := map[string][]string{}
	srows, err := conn.Query(ctx, "SELECT name, indexes::text FROM _collections")
	if err != nil {
		return 0, err
	}
	for srows.Next() {
		var n, j string
		_ = srows.Scan(&n, &j)
		var l []string
		_ = json.Unmarshal([]byte(j), &l)
		stored[n] = l
	}
	srows.Close()
	cols, err := readSourceCollections(ctx, src)
	if err != nil {
		return 0, err
	}
	bad, checked := 0, 0
	for _, c := range cols {
		names := map[string]bool{}
		for _, i := range stored[c.Name] {
			names[indexName(i)] = true
		}
		for n := range names {
			checked++
			if !phys[c.Name][pgIdent(n)] {
				bad++
				fmt.Printf("  index %s is stored for %s but does not exist\n", n, c.Name)
			}
		}
		for _, i := range c.Indexes {
			rw := rewriteIndex(i, boolColumns(c))
			n := indexName(rw)
			checked++
			if !phys[c.Name][pgIdent(n)] || (!c.System && !names[n]) {
				bad++
				fmt.Printf("  index %s of %s is missing (physical %v, stored %v)\n", n, c.Name, phys[c.Name][n], names[n])
				continue
			}
			// same index name is not enough: uniqueness and the partial-index predicate must match too
			if want, got := signatureOf(rw), signatureOf(physDef[c.Name][pgIdent(n)]); !want.equal(got) {
				bad++
				fmt.Printf("  index %s of %s differs from the source: want %+v, have %+v (%s)\n", n, c.Name, want, got, physDef[c.Name][pgIdent(n)])
			}
		}
	}
	fmt.Printf("verify: %d index checks (stored list vs physical vs source), %d problems\n", checked, bad)
	return bad, nil
}
