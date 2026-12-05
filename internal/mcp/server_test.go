package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/test-zeus-ai/burrowdb/internal/client"
)

// session starts the MCP server in memory against a fake burrowDB that counts write requests.
func session(t *testing.T, o Options) (*sdk.ClientSession, *atomic.Int32) {
	t.Helper()
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(api.Close)
	srv := New(client.New(api.URL, "tok"), o)
	st, ct := sdk.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, &writes
}

func toolNames(t *testing.T, cs *sdk.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	sort.Strings(out)
	return out
}

func call(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func text(r *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestWritesNeedConfirmAndSendNothingWithout(t *testing.T) {
	cs, writes := session(t, Options{})
	res := call(t, cs, "create_record", map[string]any{"collection": "posts", "data": map[string]any{"title": "x"}})
	if !res.IsError || !strings.Contains(text(res), "confirm=true") || writes.Load() != 0 {
		t.Fatalf("without confirm: error=%v text=%q writes=%d", res.IsError, text(res), writes.Load())
	}
	res = call(t, cs, "create_record", map[string]any{"collection": "posts", "data": map[string]any{"title": "x"}, "confirm": true})
	if res.IsError || writes.Load() != 1 {
		t.Fatalf("with confirm: error=%v text=%q writes=%d", res.IsError, text(res), writes.Load())
	}
}

func TestSystemCollectionsNeedTheFlag(t *testing.T) {
	cs, writes := session(t, Options{})
	res := call(t, cs, "create_record", map[string]any{"collection": "_superusers", "data": map[string]any{"email": "a@b.c"}, "confirm": true})
	if !res.IsError || writes.Load() != 0 {
		t.Fatalf("_superusers write must be refused: %q writes=%d", text(res), writes.Load())
	}
	res = call(t, cs, "save_collection", map[string]any{"collection": map[string]any{"name": "_mfas"}, "confirm": true})
	if !res.IsError || writes.Load() != 0 {
		t.Fatalf("system collection schema write must be refused: %q", text(res))
	}

	cs, writes = session(t, Options{AllowSystemCollections: true})
	res = call(t, cs, "create_record", map[string]any{"collection": "_superusers", "data": map[string]any{"email": "a@b.c"}, "confirm": true})
	if res.IsError || writes.Load() != 1 {
		t.Fatalf("allowed: %q writes=%d", text(res), writes.Load())
	}
}

func TestDotSegmentNamesSendNothing(t *testing.T) {
	cs, writes := session(t, Options{})
	res := call(t, cs, "delete_record", map[string]any{"collection": "..", "id": "x", "confirm": true})
	if !res.IsError || writes.Load() != 0 {
		t.Fatalf("collection \"..\" must be refused: %q writes=%d", text(res), writes.Load())
	}
}

func TestToolSets(t *testing.T) {
	ro, _ := session(t, Options{ReadOnly: true, AllowSQL: true})
	for _, n := range toolNames(t, ro) {
		switch n {
		case "create_record", "update_record", "delete_record", "save_collection", "import_collections", "sql", "create_backup":
			t.Errorf("read-only registers %s", n)
		}
	}
	def, _ := session(t, Options{})
	for _, n := range toolNames(t, def) {
		if n == "sql" {
			t.Error("sql must need AllowSQL")
		}
	}
	withSQL, _ := session(t, Options{AllowSQL: true})
	found := false
	for _, n := range toolNames(t, withSQL) {
		found = found || n == "sql"
	}
	if !found {
		t.Error("AllowSQL must register sql")
	}
}
