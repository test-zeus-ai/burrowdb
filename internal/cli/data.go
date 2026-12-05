package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/test-zeus-ai/burrowdb/internal/client"
	"golang.org/x/term"
)

func newLoginCmd() *cobra.Command {
	var email, collection string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in and store the token for this server (~/.burrow/credentials.json, mode 0600)",
		Long: "Sign in as a superuser (default) or a user of an auth collection.\n" +
			"The password is read from BURROW_PASSWORD, from stdin with --password-stdin, or prompted (without echo) in a terminal.",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			pass := os.Getenv("BURROW_PASSWORD")
			if passwordStdin {
				line, err := bufio.NewReader(os.Stdin).ReadString('\n')
				if err != nil && line == "" {
					return fmt.Errorf("read password from stdin: %w", err)
				}
				pass = strings.TrimRight(line, "\r\n")
			}
			if pass == "" && !passwordStdin && term.IsTerminal(int(os.Stdin.Fd())) {
				fmt.Fprint(os.Stderr, "Password: ")
				b, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Fprintln(os.Stderr)
				if err != nil {
					return fmt.Errorf("read password: %w", err)
				}
				pass = string(b)
			}
			if pass == "" {
				return usageError{"no password: set BURROW_PASSWORD, use --password-stdin, or run in a terminal to be prompted"}
			}
			if email == "" {
				email = os.Getenv("BURROW_EMAIL")
			}
			if email == "" {
				return usageError{"--email (or BURROW_EMAIL) is required"}
			}
			rec, err := c.AuthWithPassword(ctx(), collection, email, pass)
			if err != nil {
				return err
			}
			if err := client.SaveToken(c.BaseURL, c.Token); err != nil {
				return err
			}
			return emit(map[string]any{"url": c.BaseURL, "collection": collection, "id": rec["id"], "email": rec["email"], "stored": true})
		},
	}
	cmd.Flags().StringVar(&email, "email", "", "account email (default $BURROW_EMAIL)")
	cmd.Flags().StringVar(&collection, "collection", "_superusers", "auth collection")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "read the password from stdin")
	return cmd
}

func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Forget the stored token for this server",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			return client.SaveToken(c.BaseURL, "")
		},
	}
}

func newCollectionsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "collections", Aliases: []string{"collection", "col"}, Short: "List, show, import and delete collections (schema as code)"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List collections",
		RunE: func(cmd *cobra.Command, args []string) error {
			var out json.RawMessage
			q := url.Values{"perPage": {"500"}, "sort": {"name"}}
			if err := clientFromFlags().Do(ctx(), http.MethodGet, "/api/collections", q, nil, &out); err != nil {
				return err
			}
			return emitRaw(out, "id", "name", "type")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "get NAME", Short: "Show one collection", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodGet, "/api/collections/"+url.PathEscape(args[0]), nil, nil, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	})
	var deleteMissing bool
	imp := &cobra.Command{
		Use: "import FILE", Short: "Create or update collections from a JSON file (an array, as the dashboard exports)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := readFileOrStdin(args[0])
			if err != nil {
				return err
			}
			var cols []json.RawMessage
			if err := json.Unmarshal(raw, &cols); err != nil {
				return fmt.Errorf("%s: want a JSON array of collections: %w", args[0], err)
			}
			if err := clientFromFlags().Do(ctx(), http.MethodPut, "/api/collections/import", nil,
				map[string]any{"collections": cols, "deleteMissing": deleteMissing}, nil); err != nil {
				return err
			}
			return emit(map[string]any{"imported": len(cols), "deleteMissing": deleteMissing})
		},
	}
	imp.Flags().BoolVar(&deleteMissing, "delete-missing", false, "delete collections (and their data) that are not in the file")
	cmd.AddCommand(imp)
	cmd.AddCommand(&cobra.Command{
		Use: "create JSON|FILE", Short: "Create one collection from JSON", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := jsonArg(args[0])
			if err != nil {
				return err
			}
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodPost, "/api/collections", nil, body, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "update NAME JSON|FILE", Short: "Update one collection with a JSON patch", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := jsonArg(args[1])
			if err != nil {
				return err
			}
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodPatch, "/api/collections/"+url.PathEscape(args[0]), nil, body, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	})
	var yes bool
	del := &cobra.Command{
		Use: "delete NAME", Short: "Delete a collection and all its records", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return usageError{"deleting a collection deletes its data: pass --yes"}
			}
			return clientFromFlags().Do(ctx(), http.MethodDelete, "/api/collections/"+url.PathEscape(args[0]), nil, nil, nil)
		},
	}
	del.Flags().BoolVar(&yes, "yes", false, "confirm")
	cmd.AddCommand(del)
	return cmd
}

func newRecordsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "records", Aliases: []string{"record", "rec"}, Short: "List, read, create, update and delete records"}
	var filter, sort, expand, fields string
	var page, perPage int
	var all bool
	list := &cobra.Command{
		Use: "list COLLECTION", Short: "List records (PocketBase filter syntax)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{"page": {strconv.Itoa(page)}, "perPage": {strconv.Itoa(perPage)}}
			for k, v := range map[string]string{"filter": filter, "sort": sort, "expand": expand, "fields": fields} {
				if v != "" {
					q.Set(k, v)
				}
			}
			if !all {
				var out json.RawMessage
				if err := clientFromFlags().Do(ctx(), http.MethodGet, recordsPath(args[0]), q, nil, &out); err != nil {
					return err
				}
				return emitRaw(out, recordColumns(fields)...)
			}
			if perPage < 1 || perPage > 1000 {
				return usageError{"--per-page must be between 1 and 1000"}
			}
			items := []json.RawMessage{}
			q.Set("skipTotal", "1")
			for p := 1; ; p++ {
				q.Set("page", strconv.Itoa(p))
				var pg struct {
					Items []json.RawMessage `json:"items"`
				}
				if err := clientFromFlags().Do(ctx(), http.MethodGet, recordsPath(args[0]), q, nil, &pg); err != nil {
					return err
				}
				items = append(items, pg.Items...)
				if len(pg.Items) < perPage {
					break
				}
			}
			return emit(map[string]any{"items": items, "totalItems": len(items)}, recordColumns(fields)...)
		},
	}
	list.Flags().StringVar(&filter, "filter", "", "filter, e.g. 'status = \"open\" && created > @todayStart'")
	list.Flags().StringVar(&sort, "sort", "", "sort, e.g. '-created,id'")
	list.Flags().StringVar(&expand, "expand", "", "relations to expand")
	list.Flags().StringVar(&fields, "fields", "", "fields to return")
	list.Flags().IntVar(&page, "page", 1, "page")
	list.Flags().IntVar(&perPage, "per-page", 30, "items per page (max 1000)")
	list.Flags().BoolVar(&all, "all", false, "fetch every page")
	cmd.AddCommand(list)

	get := &cobra.Command{
		Use: "get COLLECTION ID", Short: "Read one record", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{}
			if expand != "" {
				q.Set("expand", expand)
			}
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodGet, recordsPath(args[0])+"/"+url.PathEscape(args[1]), q, nil, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	}
	get.Flags().StringVar(&expand, "expand", "", "relations to expand")
	cmd.AddCommand(get)

	var files []string
	create := &cobra.Command{
		Use: "create COLLECTION JSON|FILE|-", Short: "Create a record (--file field=path to upload files)", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return writeRecord(args[0], "", args[1], files, "")
		},
	}
	create.Flags().StringArrayVar(&files, "file", nil, "upload a file: field=path (repeatable)")
	cmd.AddCommand(create)

	var expectUpdated string
	update := &cobra.Command{
		Use: "update COLLECTION ID JSON|FILE|-", Short: "Update a record (fields not given are kept)", Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			return writeRecord(args[0], args[1], args[2], files, expectUpdated)
		},
	}
	update.Flags().StringArrayVar(&files, "file", nil, "upload a file: field=path (repeatable)")
	update.Flags().StringVar(&expectUpdated, "if-updated", "", "only update if the record's `updated` still equals this value (optimistic concurrency)")
	cmd.AddCommand(update)

	cmd.AddCommand(&cobra.Command{
		Use: "delete COLLECTION ID", Short: "Delete a record", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := clientFromFlags().Do(ctx(), http.MethodDelete, recordsPath(args[0])+"/"+url.PathEscape(args[1]), nil, nil, nil); err != nil {
				return err
			}
			return emit(map[string]any{"deleted": args[1]})
		},
	})
	return cmd
}

func writeRecord(collection, id, body string, files []string, expectUpdated string) error {
	c := clientFromFlags()
	data := map[string]any{}
	if body != "" {
		raw, err := jsonArg(body)
		if err != nil {
			return err
		}
		if m, ok := raw.(map[string]any); ok {
			data = m
		} else {
			return usageError{"record data must be a JSON object"}
		}
	}
	if expectUpdated != "" && id != "" {
		var cur map[string]any
		if err := c.Do(ctx(), http.MethodGet, recordsPath(collection)+"/"+url.PathEscape(id), url.Values{"fields": {"updated"}}, nil, &cur); err != nil {
			return err
		}
		if _, has := cur["updated"]; !has {
			return usageError{"--if-updated needs an `updated` autodate field on " + collection + " (add one with onCreate+onUpdate)"}
		}
		if fmt.Sprint(cur["updated"]) != expectUpdated {
			return &client.APIError{Status: 409, Message: fmt.Sprintf("record changed since %s (now %v)", expectUpdated, cur["updated"])}
		}
	}
	if len(files) > 0 {
		fields := map[string]string{}
		for k, v := range data {
			switch t := v.(type) {
			case string:
				fields[k] = t
			default:
				b, _ := json.Marshal(t)
				fields[k] = string(b)
			}
		}
		up := map[string]string{}
		for _, f := range files {
			k, p, ok := strings.Cut(f, "=")
			if !ok {
				return usageError{"--file wants field=path"}
			}
			up[k] = p
		}
		out, err := c.UploadRecord(ctx(), collection, id, fields, up)
		if err != nil {
			return err
		}
		return emitRaw(out)
	}
	method, path := http.MethodPost, recordsPath(collection)
	if id != "" {
		method, path = http.MethodPatch, path+"/"+url.PathEscape(id)
	}
	var out json.RawMessage
	if err := c.Do(ctx(), method, path, nil, data, &out); err != nil {
		return err
	}
	return emitRaw(out)
}

func newFilesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "files", Short: "File URLs and downloads"}
	var thumb string
	var protected bool
	url_ := &cobra.Command{
		Use: "url COLLECTION RECORD_ID FILENAME", Short: "Print the URL of a stored file", Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			u := c.BaseURL + "/api/files/" + url.PathEscape(args[0]) + "/" + url.PathEscape(args[1]) + "/" + url.PathEscape(args[2])
			q := url.Values{}
			if thumb != "" {
				q.Set("thumb", thumb)
			}
			if protected {
				var tok struct {
					Token string `json:"token"`
				}
				if err := c.Do(ctx(), http.MethodPost, "/api/files/token", nil, nil, &tok); err != nil {
					return err
				}
				q.Set("token", tok.Token)
			}
			if len(q) > 0 {
				u += "?" + q.Encode()
			}
			return emit(map[string]any{"url": u})
		},
	}
	url_.Flags().StringVar(&thumb, "thumb", "", "thumbnail size, e.g. 100x100")
	url_.Flags().BoolVar(&protected, "protected", false, "add a short-lived file token (protected files)")
	cmd.AddCommand(url_)
	var out string
	cmd.AddCommand(func() *cobra.Command {
		dl := &cobra.Command{
			Use: "download COLLECTION RECORD_ID FILENAME", Short: "Download a stored file", Args: cobra.ExactArgs(3),
			RunE: func(cmd *cobra.Command, args []string) error {
				if out == "" {
					out = args[2]
				}
				f, err := os.Create(out)
				if err != nil {
					return err
				}
				defer f.Close()
				return clientFromFlags().Download(ctx(), "/api/files/"+url.PathEscape(args[0])+"/"+url.PathEscape(args[1])+"/"+url.PathEscape(args[2]), nil, f)
			},
		}
		dl.Flags().StringVarP(&out, "out", "O", "", "output path (default the file name)")
		return dl
	}())
	return cmd
}

func newRealtimeCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "realtime", Short: "Realtime events"}
	var once bool
	watch := &cobra.Command{
		Use:   "watch TOPIC...",
		Short: "Stream realtime events as NDJSON (topic: COLLECTION, COLLECTION/* or COLLECTION/ID)",
		Long: "Stream realtime events as NDJSON. When the stream drops, watch reconnects with backoff and prints\n" +
			"a \"subscribed\" line again: events sent while it was disconnected are not replayed, so refetch then.\n" +
			"With --once it exits non-zero instead.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
			defer cancel()
			topics := make([]string, len(args))
			for i, a := range args {
				if !strings.Contains(a, "/") {
					a += "/*"
				}
				topics[i] = a
			}
			return watchRealtime(c, clientFromFlags(), topics, once, os.Stdout, os.Stderr)
		},
	}
	watch.Flags().BoolVar(&once, "once", false, "exit (non-zero) when the stream drops instead of reconnecting")
	cmd.AddCommand(watch)
	return cmd
}

// watchRealtime streams events as NDJSON to out and reconnects with backoff (up to 30 s)
// until ctx ends. Events whose data is not JSON are reported on errOut, never dropped silently.
func watchRealtime(ctx context.Context, cl *client.Client, topics []string, once bool, out, errOut io.Writer) error {
	enc := json.NewEncoder(out)
	backoff := time.Second
	for {
		connected := false
		err := cl.Subscribe(ctx, topics,
			func() {
				connected = true
				backoff = time.Second
				_ = enc.Encode(map[string]any{"event": "subscribed", "topics": topics})
			},
			func(ev client.Event) {
				if len(ev.Data) == 0 || !json.Valid(ev.Data) {
					fmt.Fprintf(errOut, "realtime: event %q with data that is not JSON (%d bytes): %.200s\n", ev.Name, len(ev.Data), string(ev.Data))
					return
				}
				if err := enc.Encode(map[string]any{"event": ev.Name, "data": ev.Data}); err != nil {
					fmt.Fprintf(errOut, "realtime: write event: %v\n", err)
				}
			})
		if ctx.Err() != nil {
			return nil
		}
		var api *client.APIError
		if errors.As(err, &api) && (api.Status == 401 || api.Status == 403 || api.Status == 404 || api.Status == 400) {
			return err // reconnecting cannot fix these
		}
		if once {
			if err == nil {
				err = client.ErrStreamClosed
			}
			return err
		}
		if connected {
			backoff = time.Second
		}
		fmt.Fprintf(errOut, "realtime: %v; reconnecting in %s\n", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func newSQLCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sql QUERY",
		Short: "Run SQL on the data database through the superuser SQL console (PostgreSQL SQL, one statement)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodPost, "/api/sql", nil, map[string]any{"query": args[0]}, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	}
}

func newLogsCmd() *cobra.Command {
	var filter string
	var perPage int
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Request and app logs from the logs database (superuser)",
		RunE: func(cmd *cobra.Command, args []string) error {
			q := url.Values{"perPage": {strconv.Itoa(perPage)}, "sort": {"-created"}}
			if filter != "" {
				q.Set("filter", filter)
			}
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodGet, "/api/logs", q, nil, &out); err != nil {
				return err
			}
			return emitRaw(out, "created", "level", "message")
		},
	}
	cmd.Flags().StringVar(&filter, "filter", "", "e.g. 'level >= 4' or 'data.status >= 500'")
	cmd.Flags().IntVar(&perPage, "per-page", 50, "entries")
	return cmd
}

func newSettingsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "settings", Short: "Read and change app settings (superuser)"}
	cmd.AddCommand(&cobra.Command{
		Use: "get", Short: "Show settings (secrets are masked by the server)",
		RunE: func(cmd *cobra.Command, args []string) error {
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodGet, "/api/settings", nil, nil, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "set JSON|FILE", Short: "Patch settings, e.g. '{\"s3\":{\"enabled\":true,...}}'", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := jsonArg(args[0])
			if err != nil {
				return err
			}
			var out json.RawMessage
			if err := clientFromFlags().Do(ctx(), http.MethodPatch, "/api/settings", nil, body, &out); err != nil {
				return err
			}
			return emitRaw(out)
		},
	})
	return cmd
}

func recordsPath(collection string) string {
	return "/api/collections/" + url.PathEscape(collection) + "/records"
}

// jsonArg reads inline JSON, a file path, or "-" for stdin.
func jsonArg(arg string) (any, error) {
	raw := []byte(arg)
	if arg == "-" || (!strings.HasPrefix(strings.TrimSpace(arg), "{") && !strings.HasPrefix(strings.TrimSpace(arg), "[")) {
		b, err := readFileOrStdin(arg)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, usageError{"invalid JSON: " + err.Error()}
	}
	return v, nil
}

func readFileOrStdin(p string) ([]byte, error) {
	if p == "-" {
		var b strings.Builder
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
		for sc.Scan() {
			b.WriteString(sc.Text())
			b.WriteByte('\n')
		}
		return []byte(b.String()), sc.Err()
	}
	return os.ReadFile(p)
}

func emitRaw(raw json.RawMessage, columns ...string) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		os.Stdout.Write(raw)
		return nil
	}
	return emit(v, columns...)
}

// recordColumns are the table columns of a record list: the --fields asked for, or id and the timestamps.
func recordColumns(fields string) []string {
	var cols []string
	for _, f := range strings.Split(fields, ",") {
		if f = strings.TrimSpace(f); f != "" && !strings.ContainsAny(f, ".:*") {
			cols = append(cols, f)
		}
	}
	if len(cols) == 0 {
		return []string{"id", "created", "updated"}
	}
	return cols
}
