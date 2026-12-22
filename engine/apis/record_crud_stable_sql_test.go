package apis_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

// paramValues matches the values that the query log puts in place of the parameters.
var paramValues = regexp.MustCompile(`'[^']*'|\btrue\b|\bfalse\b|<nil>|-?\b\d+(\.\d+)?\b`)

// pgx caches the description of a statement by its text, so a text that never repeats costs one more round trip each time
// and pushes the useful entries out of the cache.
func TestRequestsRepeatTheirSQL(t *testing.T) {
	t.Parallel()
	app, send, tagId := newStableSQLWorld(t)

	bodies := []string{
		`{"name":"a","n":1,"b":true,"j":{"k":1},"tags":["` + tagId + `"]}`,
		`{"name":"b","n":2.5,"b":false,"j":null,"tags":["` + tagId + `"]}`,
		`{"name":"it is \"c\"","n":-3,"j":"text","tags":["` + tagId + `"]}`,
	}
	filter := func(f string) []string {
		return []string{"/api/collections/sql_posts/records?filter=" + url.QueryEscape(f)}
	}

	scenarios := []struct {
		name, match, method string
		urls, bodies        []string
	}{
		{"create rule", "__pb_create__", http.MethodPost, []string{"/api/collections/sql_posts/records"}, bodies},
		{"multi-match filter", "multiMatchValue", http.MethodGet, filter("tags.name!='x'"), []string{""}},
		{"many to many filter", "multiMatchValue", http.MethodGet, filter("tags.name=tags.name"), []string{""}},
	}
	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			log := recordQueries(t, app, s.match)
			texts := map[string]struct{}{}
			perRequest := 0
			for i := range 9 {
				if code, body := send(s.method, s.urls[0], s.bodies[i%len(s.bodies)]); code != http.StatusOK {
					t.Fatalf("request %d: %d %s", i, code, body)
				}
				queries := log.take()
				perRequest = len(queries)
				for _, q := range queries {
					texts[paramValues.ReplaceAllString(q, "?")] = struct{}{}
				}
			}
			if perRequest == 0 {
				t.Fatal("no query matched")
			}
			if len(texts) != perRequest {
				t.Errorf("expected %d distinct statements, got %d: %v", perRequest, len(texts), slices.Collect(maps.Keys(texts)))
			}
		})
	}

	// the rule still decides
	if code, _ := send(http.MethodPost, "/api/collections/sql_posts/records", `{"name":""}`); code != http.StatusBadRequest {
		t.Errorf("expected the create rule to refuse an empty name, got %d", code)
	}
}

func BenchmarkRecordCreateWithRule(b *testing.B) {
	_, send, tagId := newStableSQLWorld(b)
	for b.Loop() {
		if code, body := send(http.MethodPost, "/api/collections/sql_posts/records", `{"name":"a","n":1,"tags":["`+tagId+`"]}`); code != http.StatusOK {
			b.Fatal(code, body)
		}
	}
}

func BenchmarkMultiMatchFilter(b *testing.B) {
	_, send, _ := newStableSQLWorld(b)
	target := "/api/collections/sql_posts/records?skipTotal=1&filter=" + url.QueryEscape("tags.name!='x'")
	for b.Loop() {
		if code, body := send(http.MethodGet, target, ""); code != http.StatusOK {
			b.Fatal(code, body)
		}
	}
}

// newStableSQLWorld returns an app with a collection whose create rule and filters go through a multiple relation, a
// function that sends a guest request to it, and the id of a related record.
func newStableSQLWorld(t testing.TB) (app *tests.TestApp, send func(method, url, body string) (int, string), tagId string) {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	open, tagRule := "", `name != "" && tags.name != "blocked"`
	listRule := `name != ""`
	tags := core.NewBaseCollection("sql_tags")
	tags.Fields.Add(&core.TextField{Name: "name"})
	tags.ListRule, tags.ViewRule = &listRule, &listRule
	if err := app.Save(tags); err != nil {
		t.Fatal(err)
	}
	tag := core.NewRecord(tags)
	tag.Set("name", "ok")
	if err := app.Save(tag); err != nil {
		t.Fatal(err)
	}
	posts := core.NewBaseCollection("sql_posts")
	posts.Fields.Add(
		&core.TextField{Name: "name"}, &core.NumberField{Name: "n"}, &core.BoolField{Name: "b"}, &core.JSONField{Name: "j"},
		&core.RelationField{Name: "tags", CollectionId: tags.Id, MaxSelect: 5},
	)
	posts.ListRule, posts.ViewRule, posts.CreateRule = &open, &open, &tagRule
	if err := app.Save(posts); err != nil {
		t.Fatal(err)
	}

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	send = func(method, url, body string) (int, string) {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	return app, send, tag.Id
}
