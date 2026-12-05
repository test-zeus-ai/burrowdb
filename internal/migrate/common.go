package migrate

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	_ "modernc.org/sqlite"
)

// ---------------------------------------------------------------------------------------------
// connections

func openSQLite(path string, readOnly bool) (*sql.DB, error) {
	if path == "" {
		return nil, fmt.Errorf("-sqlite is required")
	}
	mode := "rwc"
	if readOnly {
		mode = "ro"
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode="+mode+"&_pragma=busy_timeout(60000)&_pragma=query_only("+map[bool]string{true: "1", false: "0"}[readOnly]+")")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, db.Ping()
}

// checkPGURL accepts only a URL-form DSN (postgres://user:pass@host:port/db?...). A keyword DSN
// ("host=... dbname=...") does not fail url.Parse, so it would silently lose host, user and
// password and connect wherever the PG* environment or the socket defaults point.
func checkPGURL(dsn string) (*url.URL, error) {
	if dsn == "" {
		return nil, fmt.Errorf("-pg-url (or BURROW_POSTGRES_DIRECT_URL) is required: postgres://USER@HOST:5432/postgres (put the password in PGPASSWORD to keep it out of the process list)")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return nil, fmt.Errorf("-pg-url must be a URL such as postgres://USER@HOST:5432/postgres?sslmode=require (keyword DSNs are not accepted)")
	}
	return u, nil
}

// pgDSN returns the DSN for the named database on the server of o.pgURL.
func (o *options) pgDSN(dbname string) (string, error) {
	u, err := checkPGURL(o.pgURL)
	if err != nil {
		return "", err
	}
	u.Path = "/" + dbname
	u.RawPath = ""
	return u.String(), nil
}

func (o *options) pgConn(ctx context.Context, dbname string) (*pgx.Conn, error) {
	dsn, err := o.pgDSN(dbname)
	if err != nil {
		return nil, err
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", dbname, redactErr(err, o.pgURL))
	}
	return c, nil
}

// redactErr removes the password of dsn from an error message.
func redactErr(err error, dsn string) error {
	u, perr := url.Parse(dsn)
	if perr != nil || u.User == nil {
		return err
	}
	pass, ok := u.User.Password()
	if !ok || pass == "" || !strings.Contains(err.Error(), pass) {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), pass, "xxxxx"))
}

// ---------------------------------------------------------------------------------------------
// table and column metadata

// pgCol describes a target column.
type pgCol struct {
	Name    string
	Kind    string // bool, time, json, float, int, text
	NotNull bool
	Default string // raw column_default
}

func kindOf(dataType string) string {
	switch dataType {
	case "boolean":
		return "bool"
	case "timestamp without time zone", "timestamp with time zone", "date":
		return "time"
	case "jsonb", "json":
		return "json"
	case "double precision", "numeric", "real":
		return "float"
	case "integer", "bigint", "smallint":
		return "int"
	default:
		return "text"
	}
}

func pgColumns(ctx context.Context, c *pgx.Conn, table string) ([]pgCol, error) {
	rows, err := c.Query(ctx, `SELECT column_name, data_type, is_nullable, coalesce(column_default,'')
		FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 ORDER BY ordinal_position`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgCol
	for rows.Next() {
		var n, t, nullable, def string
		if err := rows.Scan(&n, &t, &nullable, &def); err != nil {
			return nil, err
		}
		out = append(out, pgCol{Name: n, Kind: kindOf(t), NotNull: nullable == "NO", Default: def})
	}
	return out, rows.Err()
}

func qident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func qlite(s string) string  { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// sqliteTables lists the user tables of a SQLite file (without sqlite_*, shadow and FTS tables, and without the
// bookkeeping tables _litestream_seq and _litestream_lock that the Litestream replication tool adds to a database it
// replicates; they have no Postgres counterpart).
func sqliteTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT LIKE '\_litestream\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func sqliteColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+qlite(table)+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// keyColumn is the column used for keyset pagination and conflict handling.
func keyColumn(table string, cols []pgCol) string {
	if table == "_migrations" {
		return "file"
	}
	return "id"
}

// upsertTables are tables whose target rows already exist after the schema step (defaults) and must take the source values.
func isUpsertTable(table string) bool { return table == "_params" || table == "_migrations" }

// ---------------------------------------------------------------------------------------------
// SQLite -> Postgres value conversion

var dateLayouts = []string{
	"2006-01-02 15:04:05.000Z", "2006-01-02 15:04:05.999999999Z", "2006-01-02 15:04:05Z",
	"2006-01-02T15:04:05.999999999Z", "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02",
	// Go's time.Time.String(), which some applications store in a date field: with a numeric offset and a zone name.
	goTimeLayout,
}

const goTimeLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

// stripMonotonic drops the " m=+561.58" monotonic clock suffix time.Time.String() appends to a time taken with time.Now.
func stripMonotonic(s string) string {
	if i := strings.LastIndex(s, " m="); i > 0 {
		return s[:i]
	}
	return s
}

// isGoTimeString reports whether s is time.Time.String() output (a date that is not in a storage layout).
func isGoTimeString(s string) bool {
	if _, err := time.Parse(goTimeLayout, stripMonotonic(s)); err != nil {
		return false
	}
	for _, l := range dateLayouts[:len(dateLayouts)-1] {
		if _, err := time.Parse(l, s); err == nil {
			return false
		}
	}
	return true
}

func parseDate(s string) (time.Time, error) {
	s = stripMonotonic(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable date %q", s)
}

// jsonNul decides what happens to a NUL in a JSON value: Postgres jsonb cannot store `\u0000` (or a raw NUL) and
// SQLite does. replace (default) writes U+FFFD in its place and counts and logs the rows; fail stops at the first such value. It applies to copy, verify and
// verify-sqlite alike, so the checksums stay comparable.
var jsonNul = "replace"

const jsonNulReplacement = `\ufffd`

// sanitizeJSONNul replaces every `\u0000` escape in a JSON text and every raw NUL byte with U+FFFD and returns the
// number replaced. The scan consumes escapes in pairs, so `\\u0000` (an escaped backslash and the text u0000) is
// left alone.
func sanitizeJSONNul(s string) (string, int) {
	if !strings.ContainsRune(s, 0) && !strings.Contains(s, `\u0000`) {
		return s, 0
	}
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == 0:
			b.WriteString(jsonNulReplacement)
			n++
			i++
		case c == '\\' && i+1 < len(s):
			if strings.HasPrefix(s[i:], `\u0000`) {
				b.WriteString(jsonNulReplacement)
				n++
				i += 6
			} else {
				b.WriteByte(c)
				b.WriteByte(s[i+1])
				i += 2
			}
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), n
}

// emptyAutodate decides what happens to an empty value in a NOT NULL date column (an autodate "created" that the
// source holds as ”): fail (default, lists the rows), updated (use the row's own "updated" value, else the epoch),
// or epoch. It is set from -empty-autodate and applies to copy, verify and verify-sqlite alike.
var emptyAutodate = "fail"

// fallbackTime is used when the "updated" fallback is empty as well (by default the time the migration ran).
// Pass the same -fallback-time to copy, verify and verify-sqlite; the default is the start of the process.
var fallbackTime = time.Now().UTC().Truncate(time.Millisecond)

// affectedRow records one row whose empty NOT NULL date was filled.
type affectedRow struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	ID     string `json:"id"`
	Filled string `json:"filled_with"`
	// Reason is empty for an empty required date; otherwise json-nul or go-time-string.
	Reason string `json:"reason,omitempty"`
}

const (
	reasonJSONNul    = "json-nul"
	reasonGoTimeText = "go-time-string"
)

func noteAffected(table, col, id, filled, reason string) {
	affectedMu.Lock()
	affectedRows = append(affectedRows, affectedRow{table, col, id, filled, reason})
	affectedMu.Unlock()
}

// affectedCount counts the logged rows of one reason ("" is the empty-required-date fill).
func affectedCount(reason string) int {
	affectedMu.Lock()
	defer affectedMu.Unlock()
	n := 0
	for _, r := range affectedRows {
		if r.Reason == reason {
			n++
		}
	}
	return n
}

var (
	affectedMu   sync.Mutex
	affectedRows []affectedRow
)

var errEmptyRequiredDate = fmt.Errorf("empty date in a NOT NULL column")

// stats counts the conversions that changed a value, per "table.column: reason".
type stats map[string]int64

func (s stats) add(table, col, reason string) { s[table+"."+col+": "+reason]++ }

// defaultValue evaluates the simple literal defaults the fork generates (”::text, 'null'::jsonb, '[]'::jsonb, 0, false, NULL).
func defaultValue(c pgCol) (any, bool) {
	d := strings.TrimSpace(c.Default)
	if d == "" {
		return nil, false
	}
	if i := strings.Index(d, "::"); i >= 0 {
		d = d[:i]
	}
	d = strings.TrimSpace(d)
	switch {
	case strings.EqualFold(d, "null"):
		return nil, c.Kind != "json" || true
	case strings.HasPrefix(d, "'") && strings.HasSuffix(d, "'") && len(d) >= 2:
		lit := strings.ReplaceAll(d[1:len(d)-1], "''", "'")
		switch c.Kind {
		case "bool":
			return lit == "true" || lit == "t" || lit == "1", true
		case "float":
			f, _ := strconv.ParseFloat(lit, 64)
			return f, true
		case "int":
			n, _ := strconv.ParseInt(lit, 10, 64)
			return n, true
		case "time":
			t, err := parseDate(lit)
			return t, err == nil
		}
		return lit, true
	case strings.EqualFold(d, "true"):
		return true, true
	case strings.EqualFold(d, "false"):
		return false, true
	}
	if f, err := strconv.ParseFloat(d, 64); err == nil {
		if c.Kind == "int" {
			return int64(f), true
		}
		return f, true
	}
	return nil, false
}

// toPG converts one SQLite value for a target column. It returns a value pgx can encode.
func toPG(table string, c pgCol, v any, st stats, strict bool) (any, error) {
	fallback := func(reason string) (any, error) {
		if d, ok := defaultValue(c); ok {
			st.add(table, c.Name, reason+" -> default")
			return d, nil
		}
		if !c.NotNull {
			st.add(table, c.Name, reason+" -> NULL")
			return nil, nil
		}
		return nil, fmt.Errorf("%s.%s: %s and the column is NOT NULL without a usable default", table, c.Name, reason)
	}
	switch c.Kind {
	case "bool":
		switch x := v.(type) {
		case nil:
			return fallback("NULL bool")
		case int64:
			return x != 0, nil
		case float64:
			return x != 0, nil
		case bool:
			return x, nil
		case string:
			switch strings.ToLower(x) {
			case "1", "true", "t":
				return true, nil
			case "0", "false", "f":
				return false, nil
			case "":
				return fallback("empty bool")
			}
		case []byte:
			return toPG(table, c, string(x), st, strict)
		}
		return nil, fmt.Errorf("%s.%s: cannot convert %T(%v) to boolean", table, c.Name, v, v)
	case "time":
		switch x := v.(type) {
		case nil:
			if _, ok := defaultValue(c); !ok && c.NotNull {
				return nil, errEmptyRequiredDate
			}
			return fallback("NULL date")
		case time.Time:
			return x.UTC(), nil
		case string:
			if x == "" {
				if _, ok := defaultValue(c); !ok && c.NotNull {
					return nil, errEmptyRequiredDate
				}
				return fallback("empty date")
			}
			t, err := parseDate(x)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", table, c.Name, err)
			}
			return t, nil
		case []byte:
			return toPG(table, c, string(x), st, strict)
		}
		return nil, fmt.Errorf("%s.%s: cannot convert %T to timestamp", table, c.Name, v)
	case "json":
		var s string
		switch x := v.(type) {
		case nil:
			return fallback("NULL json")
		case string:
			s = x
		case []byte:
			s = string(x)
		case int64:
			s = strconv.FormatInt(x, 10)
		case float64:
			s = strconv.FormatFloat(x, 'g', -1, 64)
		default:
			return nil, fmt.Errorf("%s.%s: cannot convert %T to json", table, c.Name, v)
		}
		if strings.TrimSpace(s) == "" {
			// SQLite keeps an empty string here and PocketBase's API returns "" for it (SQL NULL returns null);
			// keep that distinction on jsonb instead of collapsing both to NULL
			st.add(table, c.Name, `empty json text -> JSON ""`)
			return `""`, nil
		}
		if !json.Valid([]byte(s)) {
			// PocketBase stores a plain string in a single-value select/relation/file or text column that became
			// jsonb in the fork as a JSON string; treat a non-JSON string as a JSON string value
			b, _ := json.Marshal(s)
			st.add(table, c.Name, "non-JSON text -> JSON string")
			if strict {
				return nil, fmt.Errorf("%s.%s: value is not valid JSON: %.80q", table, c.Name, s)
			}
			s = string(b)
		}
		if clean, n := sanitizeJSONNul(s); n > 0 {
			if jsonNul == "fail" {
				return nil, fmt.Errorf("%s.%s: jsonb cannot store \\u0000 (%d); use -json-nul=replace to write U+FFFD", table, c.Name, n)
			}
			st.add(table, c.Name, "json NUL -> U+FFFD")
			s = clean
		}
		return s, nil
	case "float":
		switch x := v.(type) {
		case nil:
			return fallback("NULL number")
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case string:
			if x == "" {
				return fallback("empty number")
			}
			f, err := strconv.ParseFloat(x, 64)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", table, c.Name, err)
			}
			return f, nil
		case []byte:
			return toPG(table, c, string(x), st, strict)
		}
		return nil, fmt.Errorf("%s.%s: cannot convert %T to number", table, c.Name, v)
	case "int":
		switch x := v.(type) {
		case nil:
			return fallback("NULL int")
		case int64:
			return x, nil
		case float64:
			if x != math.Trunc(x) && strict {
				return nil, fmt.Errorf("%s.%s: %v is not an integer and -strict is on", table, c.Name, x)
			}
			return int64(x), nil
		case string:
			n, err := strconv.ParseInt(x, 10, 64)
			if err != nil {
				if strict {
					return nil, fmt.Errorf("%s.%s: %.40q is not an integer and -strict is on", table, c.Name, x)
				}
				return fallback("non-integer text")
			}
			return n, nil
		}
		return nil, fmt.Errorf("%s.%s: cannot convert %T to integer", table, c.Name, v)
	default: // text
		switch x := v.(type) {
		case nil:
			return fallback("NULL text")
		case string:
			if strings.ContainsRune(x, 0) {
				return nil, fmt.Errorf("%s.%s: text contains NUL", table, c.Name)
			}
			return x, nil
		case []byte:
			return string(x), nil
		case int64:
			return strconv.FormatInt(x, 10), nil
		case float64:
			return strconv.FormatFloat(x, 'g', -1, 64), nil
		case bool:
			return strconv.FormatBool(x), nil
		case time.Time:
			return x.UTC().Format("2006-01-02 15:04:05.000Z"), nil
		}
		return nil, fmt.Errorf("%s.%s: cannot convert %T to text", table, c.Name, v)
	}
}

// ---------------------------------------------------------------------------------------------
// canonical form and checksums

// canon renders a Postgres-typed value the same way whatever side it came from.
func canon(c pgCol, v any) string {
	if v == nil {
		return `\N`
	}
	switch c.Kind {
	case "bool":
		if b, ok := v.(bool); ok && b {
			return "t"
		}
		return "f"
	case "time":
		if t, ok := v.(time.Time); ok {
			return t.UTC().Format("2006-01-02 15:04:05.000")
		}
	case "json":
		var x any
		switch j := v.(type) {
		case string:
			if err := json.Unmarshal([]byte(j), &x); err != nil {
				return "invalid-json:" + j
			}
		case []byte:
			if err := json.Unmarshal(j, &x); err != nil {
				return "invalid-json:" + string(j)
			}
		default:
			x = j
		}
		b, _ := json.Marshal(normJSON(x)) // map keys sorted by encoding/json
		return string(b)
	case "float":
		switch f := v.(type) {
		case pgtype.Numeric: // numeric columns come back as a struct
			g, err := f.Float64Value()
			if err != nil || !g.Valid {
				return `\N`
			}
			return strconv.FormatFloat(g.Float64, 'g', -1, 64)
		case float32:
			return strconv.FormatFloat(float64(f), 'g', -1, 32)
		case float64:
			return strconv.FormatFloat(f, 'g', -1, 64)
		case int64:
			return strconv.FormatFloat(float64(f), 'g', -1, 64)
		}
	case "int":
		switch n := v.(type) {
		case int64:
			return strconv.FormatInt(n, 10)
		case int32:
			return strconv.FormatInt(int64(n), 10)
		case int16:
			return strconv.FormatInt(int64(n), 10)
		}
	}
	return fmt.Sprint(v)
}

// normJSON makes numbers comparable (an integer-valued float prints like the integer).
func normJSON(x any) any {
	switch t := x.(type) {
	case map[string]any:
		for k, v := range t {
			t[k] = normJSON(v)
		}
		return t
	case []any:
		for i, v := range t {
			t[i] = normJSON(v)
		}
		return t
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return int64(t)
		}
	}
	return x
}

// tableSum accumulates an order independent checksum of canonical rows.
type tableSum struct {
	Rows int64  `json:"rows"`
	Sum  uint64 `json:"sum"`
	Xor  uint64 `json:"xor"`
}

func (t *tableSum) add(cols []pgCol, key string, vals []any, skip map[string]bool) {
	var sb strings.Builder
	for i, c := range cols {
		if skip[c.Name] {
			continue
		}
		sb.WriteString(c.Name)
		sb.WriteByte('=')
		sb.WriteString(canon(c, vals[i]))
		sb.WriteByte('\x1f')
	}
	h := md5.Sum([]byte(sb.String()))
	u := binary.BigEndian.Uint64(h[:8])
	t.Rows++
	t.Sum += u
	t.Xor ^= u
}

func (t tableSum) String() string {
	return fmt.Sprintf("%d rows sum=%016x xor=%016x", t.Rows, t.Sum, t.Xor)
}

// sampled reports whether a key is in the deterministic key sample.
func sampled(key string, pct int) bool {
	h := md5.Sum([]byte(key))
	return int(binary.BigEndian.Uint32(h[:4])%100) < pct
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// jsonOf marshals a value for reports.
func jsonOf(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// convertRow converts one source row for the target columns, applying the -empty-autodate policy.
func convertRow(table string, cols []pgCol, raw []any, st stats, strict bool) ([]any, error) {
	row := make([]any, len(cols))
	rowID := ""
	for j, oc := range cols {
		if oc.Name == "id" || (table == "_migrations" && oc.Name == "file") {
			rowID = fmt.Sprint(raw[j])
		}
	}
	for i, c := range cols {
		noteConversions(table, c, raw[i], rowID)
		v, err := toPG(table, c, raw[i], st, strict)
		if err == errEmptyRequiredDate {
			if emptyAutodate == "fail" {
				return nil, fmt.Errorf("%s.%s: empty date and the column is NOT NULL (use -empty-autodate=updated|epoch to fill it)", table, c.Name)
			}
			t := time.Unix(0, 0).UTC()
			filled := "epoch"
			if emptyAutodate == "updated" {
				t, filled = fallbackTime, "migration timestamp (updated is empty too)"
				for j, oc := range cols {
					if oc.Name == "updated" {
						if s, ok := raw[j].(string); ok && s != "" {
							if pt, perr := parseDate(s); perr == nil {
								t, filled = pt, "updated"
							}
						}
					}
				}
			}
			st.add(table, c.Name, "empty required date -> "+emptyAutodate)
			id := ""
			for j, oc := range cols {
				if oc.Name == "id" || (table == "_migrations" && oc.Name == "file") {
					id = fmt.Sprint(raw[j])
				}
			}
			noteAffected(table, c.Name, id, filled, "")
			v, err = t, nil
		}
		if err != nil {
			return nil, err
		}
		row[i] = v
	}
	return row, nil
}

// noteConversions logs the row id of a value toPG is about to change on purpose: a NUL in JSON (replaced with U+FFFD) or a
// date stored as Go's time.String(). The counts are in the stats; the ids are what an operator needs to look at the rows.
func noteConversions(table string, c pgCol, v any, id string) {
	var text string
	switch x := v.(type) {
	case string:
		text = x
	case []byte:
		text = string(x)
	default:
		return
	}
	switch c.Kind {
	case "json":
		if _, n := sanitizeJSONNul(text); n > 0 && jsonNul == "replace" {
			noteAffected(table, c.Name, id, fmt.Sprintf("%d NUL replaced with U+FFFD", n), reasonJSONNul)
		}
	case "time":
		if text != "" && isGoTimeString(text) {
			if t, err := parseDate(text); err == nil {
				noteAffected(table, c.Name, id, t.UTC().Format("2006-01-02 15:04:05.000Z"), reasonGoTimeText)
			}
		}
	}
}

// allowedConversions are the "table.column" (or "table.column:reason") entries of -allow-conversion: conversions that put a
// default or NULL where the source held something else, and that an operator has looked at and accepted.
var allowedConversions []string

// unallowedConversions are the conversions that replaced a value with a default or NULL and are not on the allow-list. A
// verify run applies the same conversion to the source, so it cannot see them: only this check keeps a lossy copy from
// passing as clean.
func unallowedConversions(conv stats) []string {
	var out []string
	for key, n := range conv {
		if !strings.Contains(key, "-> default") && !strings.Contains(key, "-> NULL") {
			continue
		}
		colPart, reason, _ := strings.Cut(key, ": ")
		allowed := false
		for _, a := range allowedConversions {
			name, wantReason, hasReason := strings.Cut(a, ":")
			if name == colPart && (!hasReason || strings.Contains(reason, wantReason)) {
				allowed = true
			}
		}
		if !allowed {
			out = append(out, fmt.Sprintf("%s (%d)", key, n))
		}
	}
	sort.Strings(out)
	return out
}

// writeReport writes a JSON report readable by the owner only: reports name tables, record ids and
// sometimes values.
func writeReport(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}
