package core_test

import (
	"regexp"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/search"
)

// placeholder names are random but do not reach the database: they become $1, $2, ...
var placeholderNames = regexp.MustCompile(`\{:\w+\}`)

// A filter over relations whose collections have relation list rules must give the same SQL every time (pgx caches the
// description of a statement by its text) and still keep the joins of each rule apart.
func TestListRuleJoinAliasesAreStableAndDistinct(t *testing.T) {
	t.Parallel()
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	owner := core.NewBaseCollection("alias_owner")
	owner.Fields.Add(&core.TextField{Name: "name"})
	if err := app.Save(owner); err != nil {
		t.Fatal(err)
	}
	rule := "owner.name != ''"
	item := core.NewBaseCollection("alias_item")
	item.Fields.Add(&core.TextField{Name: "name"}, &core.RelationField{Name: "owner", CollectionId: owner.Id, MaxSelect: 1})
	item.ListRule = &rule
	if err := app.Save(item); err != nil {
		t.Fatal(err)
	}
	pair := core.NewBaseCollection("alias_pair")
	pair.Fields.Add(
		&core.RelationField{Name: "a", CollectionId: item.Id, MaxSelect: 1},
		&core.RelationField{Name: "b", CollectionId: item.Id, MaxSelect: 1},
	)
	if err := app.Save(pair); err != nil {
		t.Fatal(err)
	}

	save := func(c *core.Collection, data map[string]any) string {
		r := core.NewRecord(c)
		r.Load(data)
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		return r.Id
	}
	named, unnamed := save(owner, map[string]any{"name": "x"}), save(owner, map[string]any{"name": ""})
	visible, hidden := save(item, map[string]any{"name": "i", "owner": named}), save(item, map[string]any{"name": "i", "owner": unnamed})
	want := save(pair, map[string]any{"a": visible, "b": visible})
	save(pair, map[string]any{"a": visible, "b": hidden})
	save(pair, map[string]any{"a": hidden, "b": visible})

	texts := map[string]struct{}{}
	for range 5 {
		resolver := core.NewRecordFieldResolver(app, pair, &core.RequestInfo{}, false)
		expr, err := search.FilterData("a.name = 'i' && b.name = 'i'").BuildExpr(resolver)
		if err != nil {
			t.Fatal(err)
		}
		query := app.RecordQuery(pair).AndWhere(expr)
		if err := resolver.UpdateQuery(query); err != nil {
			t.Fatal(err)
		}
		texts[placeholderNames.ReplaceAllString(query.Build().SQL(), "{:}")] = struct{}{}

		records := []*core.Record{}
		if err := query.All(&records); err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 || records[0].Id != want {
			t.Fatalf("expected only %s, got %d records", want, len(records))
		}
	}
	if len(texts) != 1 {
		t.Errorf("expected one statement, got %d", len(texts))
	}
}
