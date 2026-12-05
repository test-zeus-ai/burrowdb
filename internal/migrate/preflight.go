package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// cmdPreflight scans every text value of the frozen snapshot for what Postgres refuses at COPY: invalid UTF-8, and a NUL byte
// in a text column (jsonb takes neither a NUL; -json-nul=replace handles those in JSON columns, and the scan counts them
// separately). The source is read-only during the window, so nothing found there can be fixed then: run this the day before,
// on the snapshot, and decide what to do with each row.
func cmdPreflight(o *options) error {
	ctx := context.Background()
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	tables, err := sqliteTables(ctx, src)
	if err != nil {
		return err
	}
	var problems []string
	var nulJSON int
	for _, table := range tables {
		found, jsonNul, err := preflightTable(ctx, src, table)
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		problems = append(problems, found...)
		nulJSON += jsonNul
	}
	sort.Strings(problems)
	fmt.Printf("preflight: %d tables scanned; %d NUL values in JSON columns (handled by -json-nul=%s)\n", len(tables), nulJSON, jsonNul)
	if len(problems) == 0 {
		fmt.Println("preflight: no invalid UTF-8 and no NUL in a text column")
		return nil
	}
	for _, p := range problems {
		fmt.Println("  " + p)
	}
	return fmt.Errorf("%d values Postgres will refuse at COPY: fix them in the snapshot's source of truth before the window, or decide per row", len(problems))
}

type scanCol struct {
	name   string
	isJSON bool
}

func preflightTable(ctx context.Context, db *sql.DB, table string) (problems []string, nulInJSON int, err error) {
	info, err := db.QueryContext(ctx, "PRAGMA table_info("+qlite(table)+")")
	if err != nil {
		return nil, 0, err
	}
	var cols []scanCol
	for info.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := info.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			info.Close()
			return nil, 0, err
		}
		cols = append(cols, scanCol{name: name, isJSON: strings.EqualFold(typ, "JSON")})
	}
	info.Close()
	if len(cols) == 0 {
		return nil, 0, nil
	}
	list := joinMap(cols, func(c scanCol) string { return qlite(c.name) })
	rows, err := db.QueryContext(ctx, "SELECT "+list+" FROM "+qlite(table))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	bad := map[string]int{}
	sample := map[string]string{}
	idIdx := -1
	for i, c := range cols {
		if c.name == "id" {
			idIdx = i
		}
	}
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, 0, err
		}
		id := ""
		if idIdx >= 0 {
			id = fmt.Sprint(raw[idIdx])
		}
		for i, v := range raw {
			var text string
			switch x := v.(type) {
			case string:
				text = x
			case []byte:
				text = string(x)
			default:
				continue
			}
			key := ""
			switch {
			case !utf8.ValidString(text):
				key = table + "." + cols[i].name + ": invalid UTF-8"
			case strings.ContainsRune(text, 0) && cols[i].isJSON:
				nulInJSON++
				continue
			case strings.ContainsRune(text, 0):
				key = table + "." + cols[i].name + ": NUL byte in a text column"
			default:
				continue
			}
			bad[key]++
			if _, ok := sample[key]; !ok {
				sample[key] = id
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	for k, n := range bad {
		problems = append(problems, fmt.Sprintf("%s: %d rows (first id %s)", k, n, sample[k]))
	}
	return problems, nulInJSON, nil
}
