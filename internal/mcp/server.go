// Package mcp exposes a burrowDB server to agents over the Model Context Protocol (stdio or streamable HTTP).
//
// Every tool goes through the server's REST API with the caller's token, so the server's own API rules
// decide what an agent may read or change. Tools that change or delete data need confirm=true, and
// --read-only does not register them at all.
//
// confirm=true is a convention, not a security control: the agent sets it itself. The real gate is
// the MCP host asking a human before a tool call, and the token the server was started with. For
// that reason the raw SQL tool is only registered with AllowSQL, and record and collection writes
// on system collections (names starting with "_", such as _superusers) are refused unless
// AllowSystemCollections is set.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/test-zeus-ai/burrowdb/internal/client"
)

// Options configure the MCP server.
type Options struct {
	ReadOnly bool
	Version  string
	// AllowSQL registers the sql tool (arbitrary SQL through the superuser console).
	AllowSQL bool
	// AllowSystemCollections lets write tools touch collections whose name starts with "_".
	AllowSystemCollections bool
}

// New builds the MCP server for one burrowDB client.
func New(c *client.Client, o Options) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "burrowdb", Title: "burrowDB", Version: o.Version}, &sdk.ServerOptions{
		Instructions: "burrowDB is PocketBase on PostgreSQL. Collections hold records; filters use PocketBase syntax " +
			"(e.g. status = \"open\" && created > @todayStart). Read the schema with list_collections before writing records. " +
			"Tools that change data need confirm=true: say what you will change and get the user's go-ahead first.",
	})
	t := &tools{c: c, allowSystem: o.AllowSystemCollections}
	ro := &sdk.ToolAnnotations{ReadOnlyHint: true}
	yes := true
	no := false
	write := &sdk.ToolAnnotations{DestructiveHint: &no}
	destroy := &sdk.ToolAnnotations{DestructiveHint: &yes}

	sdk.AddTool(s, &sdk.Tool{Name: "status", Description: "Server health, readiness, version and whether the token is a superuser.", Annotations: ro}, t.status)
	sdk.AddTool(s, &sdk.Tool{Name: "list_collections", Description: "List collections with their fields, rules and indexes.", Annotations: ro}, t.listCollections)
	sdk.AddTool(s, &sdk.Tool{Name: "get_collection", Description: "Read one collection (schema, API rules, indexes).", Annotations: ro}, t.getCollection)
	sdk.AddTool(s, &sdk.Tool{Name: "list_records", Description: "List records of a collection with an optional PocketBase filter, sort, expand and fields.", Annotations: ro}, t.listRecords)
	sdk.AddTool(s, &sdk.Tool{Name: "get_record", Description: "Read one record by id.", Annotations: ro}, t.getRecord)
	sdk.AddTool(s, &sdk.Tool{Name: "file_url", Description: "URL of a file stored on a record (with a short-lived token for protected files).", Annotations: ro}, t.fileURL)
	sdk.AddTool(s, &sdk.Tool{Name: "list_logs", Description: "Recent request and app logs (superuser).", Annotations: ro}, t.listLogs)
	sdk.AddTool(s, &sdk.Tool{Name: "list_backups", Description: "List backups (superuser).", Annotations: ro}, t.listBackups)
	sdk.AddTool(s, &sdk.Tool{Name: "get_settings", Description: "App settings (superuser; secrets masked by the server).", Annotations: ro}, t.getSettings)
	if o.ReadOnly {
		return s
	}
	sdk.AddTool(s, &sdk.Tool{Name: "create_record", Description: "Create a record. Needs confirm=true.", Annotations: write}, t.createRecord)
	sdk.AddTool(s, &sdk.Tool{Name: "update_record", Description: "Update fields of a record (others kept). Needs confirm=true.", Annotations: write}, t.updateRecord)
	sdk.AddTool(s, &sdk.Tool{Name: "delete_record", Description: "Delete a record. Needs confirm=true.", Annotations: destroy}, t.deleteRecord)
	sdk.AddTool(s, &sdk.Tool{Name: "save_collection", Description: "Create a collection, or update one when name_or_id is given. Needs confirm=true.", Annotations: write}, t.saveCollection)
	sdk.AddTool(s, &sdk.Tool{Name: "import_collections", Description: "Create or update many collections at once (schema as code). delete_missing drops collections not listed, with their data. Needs confirm=true.", Annotations: destroy}, t.importCollections)
	if o.AllowSQL {
		sdk.AddTool(s, &sdk.Tool{Name: "sql", Description: "Run one SQL statement on the PostgreSQL data database through the superuser SQL console. Needs confirm=true.", Annotations: destroy}, t.sql)
	}
	sdk.AddTool(s, &sdk.Tool{Name: "create_backup", Description: "Create a backup now (superuser). Needs confirm=true.", Annotations: write}, t.createBackup)
	return s
}

type tools struct {
	c           *client.Client
	allowSystem bool
}

// checkWritable refuses writes to system collections (names starting with "_") unless allowed.
func (t *tools) checkWritable(collection string) error {
	if collection == "" {
		return fmt.Errorf("collection is required")
	}
	if strings.HasPrefix(collection, "_") && !t.allowSystem {
		return fmt.Errorf("not done: %s is a system collection; the MCP server was started without --allow-system-collections", collection)
	}
	return nil
}

// result helpers

func ok(v any) (*sdk.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fail(err)
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}}, nil, nil
}

func okRaw(raw json.RawMessage) (*sdk.CallToolResult, any, error) {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(raw)}}}, nil, nil
}

func fail(err error) (*sdk.CallToolResult, any, error) {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}}}, nil, nil
}

func needConfirm(confirm bool, what string) error {
	if confirm {
		return nil
	}
	return fmt.Errorf("not done: %s changes data. Tell the user exactly what will change, get their go-ahead, then call again with confirm=true", what)
}

func (t *tools) get(ctx context.Context, path string, q url.Values) (*sdk.CallToolResult, any, error) {
	var raw json.RawMessage
	if err := t.c.Do(ctx, http.MethodGet, path, q, nil, &raw); err != nil {
		return fail(err)
	}
	return okRaw(raw)
}

func recordsPath(col string) string { return "/api/collections/" + url.PathEscape(col) + "/records" }

// inputs

type empty struct{}

type collectionIn struct {
	Name string `json:"name" jsonschema:"collection name or id"`
}

type listRecordsIn struct {
	Collection string `json:"collection" jsonschema:"collection name or id"`
	Filter     string `json:"filter,omitempty" jsonschema:"PocketBase filter, e.g. status = 'open' && total > 10"`
	Sort       string `json:"sort,omitempty" jsonschema:"e.g. -created,id"`
	Expand     string `json:"expand,omitempty" jsonschema:"relation fields to expand"`
	Fields     string `json:"fields,omitempty" jsonschema:"fields to return"`
	Page       int    `json:"page,omitempty"`
	PerPage    int    `json:"per_page,omitempty" jsonschema:"1-500, default 30"`
}

type recordIn struct {
	Collection string `json:"collection"`
	ID         string `json:"id"`
	Expand     string `json:"expand,omitempty"`
}

type writeRecordIn struct {
	Collection string         `json:"collection"`
	ID         string         `json:"id,omitempty" jsonschema:"record id (update and delete)"`
	Data       map[string]any `json:"data,omitempty" jsonschema:"field values"`
	Confirm    bool           `json:"confirm,omitempty" jsonschema:"true only after the user agreed to this change"`
}

type fileIn struct {
	Collection string `json:"collection"`
	RecordID   string `json:"record_id"`
	Filename   string `json:"filename"`
	Thumb      string `json:"thumb,omitempty" jsonschema:"e.g. 100x100"`
	Protected  bool   `json:"protected,omitempty"`
}

type logsIn struct {
	Filter  string `json:"filter,omitempty" jsonschema:"e.g. level >= 4 or data.status >= 500"`
	PerPage int    `json:"per_page,omitempty"`
}

type saveCollectionIn struct {
	NameOrID   string         `json:"name_or_id,omitempty" jsonschema:"existing collection to update; empty creates"`
	Collection map[string]any `json:"collection" jsonschema:"collection JSON as the dashboard exports it (name, type, fields, rules, indexes)"`
	Confirm    bool           `json:"confirm,omitempty"`
}

type importIn struct {
	Collections   []map[string]any `json:"collections"`
	DeleteMissing bool             `json:"delete_missing,omitempty"`
	Confirm       bool             `json:"confirm,omitempty"`
}

type sqlIn struct {
	Query   string `json:"query" jsonschema:"one PostgreSQL statement"`
	Confirm bool   `json:"confirm,omitempty"`
}

type backupIn struct {
	Name    string `json:"name,omitempty" jsonschema:"optional, must end in .zip"`
	Confirm bool   `json:"confirm,omitempty"`
}

// read tools

func (t *tools) status(ctx context.Context, _ *sdk.CallToolRequest, _ empty) (*sdk.CallToolResult, any, error) {
	out := map[string]any{"url": t.c.BaseURL}
	var health, ready map[string]any
	if err := t.c.Do(ctx, http.MethodGet, "/api/health", nil, nil, &health); err != nil {
		return fail(err)
	}
	out["health"] = health
	if err := t.c.Do(ctx, http.MethodGet, "/readyz", nil, nil, &ready); err != nil {
		out["ready"] = false
		out["readyReason"] = err.Error()
	} else {
		out["ready"] = true
	}
	out["superuser"] = t.c.Token != "" && t.c.Do(ctx, http.MethodGet, "/api/settings", nil, nil, nil) == nil
	return ok(out)
}

func (t *tools) listCollections(ctx context.Context, _ *sdk.CallToolRequest, _ empty) (*sdk.CallToolResult, any, error) {
	return t.get(ctx, "/api/collections", url.Values{"perPage": {"500"}, "sort": {"name"}})
}

func (t *tools) getCollection(ctx context.Context, _ *sdk.CallToolRequest, in collectionIn) (*sdk.CallToolResult, any, error) {
	return t.get(ctx, "/api/collections/"+url.PathEscape(in.Name), nil)
}

func (t *tools) listRecords(ctx context.Context, _ *sdk.CallToolRequest, in listRecordsIn) (*sdk.CallToolResult, any, error) {
	q := url.Values{}
	if in.Page > 0 {
		q.Set("page", strconv.Itoa(in.Page))
	}
	per := in.PerPage
	if per <= 0 {
		per = 30
	}
	if per > 500 {
		per = 500
	}
	q.Set("perPage", strconv.Itoa(per))
	for k, v := range map[string]string{"filter": in.Filter, "sort": in.Sort, "expand": in.Expand, "fields": in.Fields} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return t.get(ctx, recordsPath(in.Collection), q)
}

func (t *tools) getRecord(ctx context.Context, _ *sdk.CallToolRequest, in recordIn) (*sdk.CallToolResult, any, error) {
	q := url.Values{}
	if in.Expand != "" {
		q.Set("expand", in.Expand)
	}
	return t.get(ctx, recordsPath(in.Collection)+"/"+url.PathEscape(in.ID), q)
}

func (t *tools) fileURL(ctx context.Context, _ *sdk.CallToolRequest, in fileIn) (*sdk.CallToolResult, any, error) {
	u := t.c.BaseURL + "/api/files/" + url.PathEscape(in.Collection) + "/" + url.PathEscape(in.RecordID) + "/" + url.PathEscape(in.Filename)
	q := url.Values{}
	if in.Thumb != "" {
		q.Set("thumb", in.Thumb)
	}
	if in.Protected {
		var tok struct {
			Token string `json:"token"`
		}
		if err := t.c.Do(ctx, http.MethodPost, "/api/files/token", nil, nil, &tok); err != nil {
			return fail(err)
		}
		q.Set("token", tok.Token)
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return ok(map[string]string{"url": u})
}

func (t *tools) listLogs(ctx context.Context, _ *sdk.CallToolRequest, in logsIn) (*sdk.CallToolResult, any, error) {
	per := in.PerPage
	if per <= 0 || per > 200 {
		per = 50
	}
	q := url.Values{"perPage": {strconv.Itoa(per)}, "sort": {"-created"}}
	if in.Filter != "" {
		q.Set("filter", in.Filter)
	}
	return t.get(ctx, "/api/logs", q)
}

func (t *tools) listBackups(ctx context.Context, _ *sdk.CallToolRequest, _ empty) (*sdk.CallToolResult, any, error) {
	return t.get(ctx, "/api/backups", nil)
}

func (t *tools) getSettings(ctx context.Context, _ *sdk.CallToolRequest, _ empty) (*sdk.CallToolResult, any, error) {
	return t.get(ctx, "/api/settings", nil)
}

// write tools

func (t *tools) send(ctx context.Context, method, path string, body any) (*sdk.CallToolResult, any, error) {
	var raw json.RawMessage
	if err := t.c.Do(ctx, method, path, nil, body, &raw); err != nil {
		return fail(err)
	}
	if len(raw) == 0 {
		return ok(map[string]any{"ok": true})
	}
	return okRaw(raw)
}

func (t *tools) createRecord(ctx context.Context, _ *sdk.CallToolRequest, in writeRecordIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "create_record"); err != nil {
		return fail(err)
	}
	if err := t.checkWritable(in.Collection); err != nil {
		return fail(err)
	}
	return t.send(ctx, http.MethodPost, recordsPath(in.Collection), in.Data)
}

func (t *tools) updateRecord(ctx context.Context, _ *sdk.CallToolRequest, in writeRecordIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "update_record"); err != nil {
		return fail(err)
	}
	if err := t.checkWritable(in.Collection); err != nil {
		return fail(err)
	}
	if in.ID == "" {
		return fail(fmt.Errorf("id is required"))
	}
	return t.send(ctx, http.MethodPatch, recordsPath(in.Collection)+"/"+url.PathEscape(in.ID), in.Data)
}

func (t *tools) deleteRecord(ctx context.Context, _ *sdk.CallToolRequest, in writeRecordIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "delete_record"); err != nil {
		return fail(err)
	}
	if err := t.checkWritable(in.Collection); err != nil {
		return fail(err)
	}
	if in.ID == "" {
		return fail(fmt.Errorf("id is required"))
	}
	return t.send(ctx, http.MethodDelete, recordsPath(in.Collection)+"/"+url.PathEscape(in.ID), nil)
}

func (t *tools) saveCollection(ctx context.Context, _ *sdk.CallToolRequest, in saveCollectionIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "save_collection"); err != nil {
		return fail(err)
	}
	name, _ := in.Collection["name"].(string)
	for _, n := range []string{in.NameOrID, name} {
		if strings.HasPrefix(n, "_") && !t.allowSystem {
			return fail(t.checkWritable(n))
		}
	}
	if in.NameOrID == "" {
		return t.send(ctx, http.MethodPost, "/api/collections", in.Collection)
	}
	return t.send(ctx, http.MethodPatch, "/api/collections/"+url.PathEscape(in.NameOrID), in.Collection)
}

func (t *tools) importCollections(ctx context.Context, _ *sdk.CallToolRequest, in importIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "import_collections"); err != nil {
		return fail(err)
	}
	for _, col := range in.Collections {
		if n, _ := col["name"].(string); strings.HasPrefix(n, "_") && !t.allowSystem {
			return fail(t.checkWritable(n))
		}
	}
	return t.send(ctx, http.MethodPut, "/api/collections/import", map[string]any{"collections": in.Collections, "deleteMissing": in.DeleteMissing})
}

func (t *tools) sql(ctx context.Context, _ *sdk.CallToolRequest, in sqlIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "sql"); err != nil {
		return fail(err)
	}
	return t.send(ctx, http.MethodPost, "/api/sql", map[string]any{"query": in.Query})
}

func (t *tools) createBackup(ctx context.Context, _ *sdk.CallToolRequest, in backupIn) (*sdk.CallToolResult, any, error) {
	if err := needConfirm(in.Confirm, "create_backup"); err != nil {
		return fail(err)
	}
	body := map[string]any{}
	if in.Name != "" {
		body["name"] = in.Name
	}
	return t.send(ctx, http.MethodPost, "/api/backups", body)
}
