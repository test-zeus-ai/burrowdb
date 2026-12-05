package core_test

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/search"
)

// TestFilterDifferential executes the filter corpus (testdata/filter_corpus.txt) through the
// record field resolver and compares matched ids with the SQLite baseline. A rule that is
// rejected at build time (a PocketBase-level validation) must be rejected on both engines.
func TestFilterDifferential(t *testing.T) {
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	authRecord, _ := app.FindRecordById("users", "4q1xlclmfloku33")
	ri := &core.RequestInfo{Context: "ctx", Headers: map[string]string{"a": "123"}, Query: map[string]string{"a": "", "b": "123"}, Body: map[string]any{"a": nil, "b": 123}, Auth: authRecord}

	fh, err := os.Open("testdata/filter_corpus.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()

	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		colName, rule := parts[0], parts[1]
		t.Run(line, func(t *testing.T) {
			collection, err := app.FindCollectionByNameOrId(colName)
			if err != nil {
				t.Fatal(err)
			}
			q := app.RecordQuery(collection)
			r := core.NewRecordFieldResolver(app, collection, ri, true)
			expr, err := search.FilterData(rule).BuildExpr(r)
			if err != nil {
				goldenCheck(t, "filter_corpus", line, "BUILDERR")
				return
			}
			if err := r.UpdateQuery(q); err != nil {
				goldenCheck(t, "filter_corpus", line, "UPDERR")
				return
			}
			goldenCheck(t, "filter_corpus", line, goldenIDs(q.AndWhere(expr)))
		})
	}
}
