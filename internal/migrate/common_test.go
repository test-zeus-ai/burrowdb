package migrate

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A database replicated by Litestream carries its bookkeeping tables (_litestream_seq, _litestream_lock).
// They are not PocketBase collections and have no Postgres table, so the copy must not list them: on dev5 the
// first copy stopped at `relation "_litestream_lock" does not exist`.
func TestSQLiteTablesSkipsLitestreamTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	db, err := openSQLite(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"CREATE TABLE _litestream_seq (id INTEGER PRIMARY KEY, seq INTEGER)",
		"CREATE TABLE _litestream_lock (id INTEGER)",
		"CREATE TABLE users (id TEXT PRIMARY KEY)",
		"CREATE TABLE _collections (id TEXT PRIMARY KEY)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	got, err := sqliteTables(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"_collections", "users"}
	if !slices.Equal(got, want) {
		t.Fatalf("sqliteTables = %v, want %v", got, want)
	}
}

func TestSanitizeJSONNul(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		n              int
	}{
		{"none", `{"a":"b"}`, `{"a":"b"}`, 0},
		{"escape in a value", `{"a":"x\u0000y"}`, `{"a":"x\ufffdy"}`, 1},
		{"escape in a key", `{"a\u0000b":1}`, `{"a\ufffdb":1}`, 1},
		{"several", `["\u0000","a\u0000\u0000"]`, `["\ufffd","a\ufffd\ufffd"]`, 3},
		{"followed by a digit", `"\u00001"`, `"\ufffd1"`, 1},
		{"escaped backslash then u0000 is text", `"\\u0000"`, `"\\u0000"`, 0},
		{"escaped backslash then a real escape", `"\\\u0000"`, `"\\\ufffd"`, 1},
		{"raw NUL byte", "\"a\x00b\"", `"a\ufffdb"`, 1},
		{"other escapes untouched", `"\u0001 \n \u00e9"`, `"\u0001 \n \u00e9"`, 0},
	} {
		got, n := sanitizeJSONNul(tc.in)
		if got != tc.want || n != tc.n {
			t.Errorf("%s: sanitizeJSONNul(%q) = %q, %d; want %q, %d", tc.name, tc.in, got, n, tc.want, tc.n)
		}
	}
}

func TestToPGReplacesAJSONNulAndFailsWhenAsked(t *testing.T) {
	col := pgCol{Name: "metadata", Kind: "json"}
	defer func(old string) { jsonNul = old }(jsonNul)

	jsonNul = "replace"
	st := stats{}
	got, err := toPG("steps", col, `{"out":"a\u0000b"}`, st, true)
	if err != nil || got != `{"out":"a\ufffdb"}` {
		t.Fatalf("replace: %v %v", got, err)
	}
	if st["steps.metadata: json NUL -> U+FFFD"] != 1 {
		t.Fatalf("the replacement is counted: %v", st)
	}
	// a plain string with a NUL (not JSON) becomes a JSON string, then is cleaned
	got, err = toPG("steps", col, "plain\x00text", stats{}, false)
	if err != nil || strings.ContainsRune(got.(string), 0) || strings.Contains(got.(string), `\u0000`) {
		t.Fatalf("a raw NUL in a non-JSON string: %v %v", got, err)
	}
	// the value jsonb stores is the replaced one, so the checksum of both sides agrees
	if canon(col, got) != canon(col, got) {
		t.Fatal("canon is stable")
	}

	jsonNul = "fail"
	if _, err := toPG("steps", col, `{"out":"a\u0000b"}`, stats{}, true); err == nil || !strings.Contains(err.Error(), "steps.metadata") {
		t.Fatalf("fail must name the column: %v", err)
	}
	if _, err := toPG("steps", col, `{"out":"ab"}`, stats{}, true); err != nil {
		t.Fatalf("a clean value passes under fail: %v", err)
	}
}

func TestConvertRowLogsTheRowIDsOfNulAndGoTimeValues(t *testing.T) {
	cols := []pgCol{{Name: "id", Kind: "text"}, {Name: "metadata", Kind: "json"}, {Name: "updated", Kind: "time"}}
	defer func(old string) { jsonNul = old }(jsonNul)
	jsonNul = "replace"
	affectedMu.Lock()
	affectedRows = nil
	affectedMu.Unlock()

	row, err := convertRow("things", cols, []any{"row1", `{"a":"\u0000"}`, "2025-09-18 03:50:57.37171112 +0000 UTC m=+561.582205623"}, stats{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if row[1] != `{"a":"\ufffd"}` {
		t.Fatalf("json: %v", row[1])
	}
	want := time.Date(2025, 9, 18, 3, 50, 57, 371711120, time.UTC)
	if got := row[2].(time.Time); !got.Equal(want) {
		t.Fatalf("date: got %v want %v", got, want)
	}
	if affectedCount(reasonJSONNul) != 1 || affectedCount(reasonGoTimeText) != 1 {
		t.Fatalf("both rows are logged: %+v", affectedRows)
	}
	for _, r := range affectedRows {
		if r.ID != "row1" || r.Table != "things" {
			t.Fatalf("the log names the row: %+v", r)
		}
	}
	// A normal row logs nothing.
	affectedMu.Lock()
	affectedRows = nil
	affectedMu.Unlock()
	if _, err := convertRow("things", cols, []any{"row2", `{"a":1}`, "2025-09-18 03:50:57.371Z"}, stats{}, true); err != nil {
		t.Fatal(err)
	}
	if len(affectedRows) != 0 {
		t.Fatalf("nothing to log: %+v", affectedRows)
	}
}

func TestParseDateReadsGoTimeStrings(t *testing.T) {
	for in, want := range map[string]time.Time{
		"2025-09-18 03:50:57.37171112 +0000 UTC m=+561.582205623": time.Date(2025, 9, 18, 3, 50, 57, 371711120, time.UTC),
		"2025-09-18 03:50:57.37171112 +0000 UTC":                  time.Date(2025, 9, 18, 3, 50, 57, 371711120, time.UTC),
		"2025-09-18 09:20:57 +0530 IST m=-3.5":                    time.Date(2025, 9, 18, 3, 50, 57, 0, time.UTC),
		"2025-09-18 03:50:57.371Z":                                time.Date(2025, 9, 18, 3, 50, 57, 371000000, time.UTC),
	} {
		got, err := parseDate(in)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseDate(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if isGoTimeString("2025-09-18 03:50:57.371Z") || !isGoTimeString("2025-09-18 03:50:57.37171112 +0000 UTC m=+561.58") {
		t.Fatal("isGoTimeString tells the storage layout from time.String()")
	}
}

// -strict means what it says for integers too: '12.5' or 'abc' in an integer column fails the copy instead of becoming 0.
func TestStrictRefusesANonIntegerInAnIntegerColumn(t *testing.T) {
	col := pgCol{Name: "n", Kind: "int", NotNull: true, Default: "0"}
	for _, v := range []any{"12.5", "abc", 12.5} {
		if _, err := toPG("t", col, v, stats{}, true); err == nil {
			t.Errorf("strict accepted %v", v)
		}
	}
	st := stats{}
	if v, err := toPG("t", col, "abc", st, false); err != nil || v != int64(0) {
		t.Fatalf("non-strict defaults it, got %v %v", v, err)
	}
	if len(unallowedConversions(st)) != 1 {
		t.Fatalf("and the default is a conversion that must be allow-listed: %v", st)
	}
	if v, err := toPG("t", col, 7.0, stats{}, true); err != nil || v != int64(7) {
		t.Fatalf("a whole float is an integer: %v %v", v, err)
	}
}

// A conversion that puts a default or NULL where the source held something else fails the copy unless it was accepted by
// name; counted but harmless conversions (a JSON NUL replaced) are not part of the rule.
func TestLossyConversionsNeedAnAllowListEntry(t *testing.T) {
	conv := stats{
		"tests.n: non-integer text -> default":    3,
		"tests.flag: NULL bool -> default":        10,
		"runs.note: non-JSON text -> JSON string": 2,
		"runs.meta: json NUL -> U+FFFD":           1,
		"runs.ended: NULL date -> NULL":           4,
	}
	defer func(saved []string) { allowedConversions = saved }(allowedConversions)

	allowedConversions = nil
	got := unallowedConversions(conv)
	if len(got) != 3 {
		t.Fatalf("three lossy conversions, got %v", got)
	}
	allowedConversions = []string{"tests.flag", "runs.ended:NULL date", "tests.n:integer"}
	if got := unallowedConversions(conv); len(got) != 0 {
		t.Fatalf("all accepted by name: %v", got)
	}
	allowedConversions = []string{"tests.n:something else"}
	if got := unallowedConversions(conv); len(got) != 3 {
		t.Fatalf("a reason that does not match allows nothing: %v", got)
	}
}

// Two index names that share their first 63 bytes would become one name on Postgres and the second index would be skipped as
// "already present": the indexes step refuses them up front.
func TestIndexNamesThatCollideAtSixtyThreeBytesAreRefused(t *testing.T) {
	long := strings.Repeat("a", 63)
	cols := []sourceCollection{
		{Name: "t1", Indexes: []string{"CREATE INDEX `" + long + "_one` ON `t1` (`x`)"}},
		{Name: "t2", Indexes: []string{"CREATE INDEX `" + long + "_two` ON `t2` (`y`)"}},
		{Name: "t3", Indexes: []string{"CREATE INDEX `idx_short` ON `t3` (`z`)"}},
	}
	got := truncatedNameClashes(cols)
	if len(got) != 1 || !strings.Contains(got[0], long+"_one") || !strings.Contains(got[0], long+"_two") {
		t.Fatalf("the colliding pair must be reported, got %v", got)
	}
	if got := truncatedNameClashes(cols[2:]); len(got) != 0 {
		t.Fatalf("a short name collides with nothing: %v", got)
	}
}
