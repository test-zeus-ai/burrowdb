package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/test-zeus-ai/burrowdb/internal/client"
	"github.com/test-zeus-ai/burrowdb/internal/migrate"
	"github.com/test-zeus-ai/burrowdb/internal/server"
)

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Health, readiness and version of the server",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := serverStatus(clientFromFlags())
			if err != nil {
				return err
			}
			return emit(st)
		},
	}
}

// serverStatus collects /api/health, /readyz and the burrow_info metric.
func serverStatus(c *client.Client) (map[string]any, error) {
	out := map[string]any{"url": c.BaseURL}
	var health map[string]any
	if err := c.Do(ctx(), http.MethodGet, "/api/health", nil, nil, &health); err != nil {
		return nil, err
	}
	out["health"] = health
	var ready map[string]any
	if err := c.Do(ctx(), http.MethodGet, "/readyz", nil, nil, &ready); err != nil {
		var api *client.APIError
		if errors.As(err, &api) {
			out["ready"] = false
			out["readyReason"] = api.Message
		} else {
			return nil, err
		}
	} else {
		out["ready"] = true
		out["readiness"] = ready
	}
	var sb strings.Builder
	if err := c.Download(ctx(), "/metrics", nil, &sb); err == nil {
		for _, line := range strings.Split(sb.String(), "\n") {
			if strings.HasPrefix(line, "burrow_info{") {
				out["info"] = strings.TrimSuffix(strings.TrimPrefix(line, "burrow_info"), " 1")
			}
			if strings.HasPrefix(line, "burrow_realtime_clients ") {
				out["realtimeClients"] = strings.TrimPrefix(line, "burrow_realtime_clients ")
			}
		}
	}
	if c.Token != "" {
		var me map[string]any
		if err := c.Do(ctx(), http.MethodPost, "/api/collections/_superusers/auth-refresh", nil, nil, &me); err == nil {
			out["auth"] = "superuser"
		} else {
			out["auth"] = "token rejected or not a superuser"
		}
	} else {
		out["auth"] = "none"
	}
	return out, nil
}

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check a deployment for the settings a cluster needs (S3 files, SMTP, auth, readiness)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			type check struct {
				Name   string `json:"name"`
				OK     bool   `json:"ok"`
				Detail string `json:"detail,omitempty"`
			}
			var checks []check
			add := func(name string, ok bool, detail string) { checks = append(checks, check{name, ok, detail}) }

			st, err := serverStatus(c)
			if err != nil {
				add("reachable", false, err.Error())
				_ = emit(map[string]any{"ok": false, "checks": checks})
				return err
			}
			add("reachable", true, c.BaseURL)
			readyDetail := ""
			if r, ok := st["readyReason"]; ok && r != nil {
				readyDetail = fmt.Sprint(r)
			}
			add("ready", st["ready"] == true, readyDetail)
			if c.Token == "" {
				add("authenticated", false, "run `burrow login` for the settings checks")
			} else {
				var settings struct {
					S3 struct {
						Enabled bool `json:"enabled"`
					} `json:"s3"`
					SMTP struct {
						Enabled bool `json:"enabled"`
					} `json:"smtp"`
					Backups struct {
						Cron string `json:"cron"`
						S3   struct {
							Enabled bool `json:"enabled"`
						} `json:"s3"`
					} `json:"backups"`
					Meta struct {
						AppURL string `json:"appURL"`
					} `json:"meta"`
				}
				if err := c.Do(ctx(), http.MethodGet, "/api/settings", nil, nil, &settings); err != nil {
					add("authenticated", false, err.Error())
				} else {
					add("authenticated", true, "superuser")
					add("files on S3-compatible storage", settings.S3.Enabled,
						"required with more than one replica: every replica must see the same files")
					add("SMTP configured", settings.SMTP.Enabled, "needed for verification and password-reset mail")
					add("scheduled backups", settings.Backups.Cron != "", settings.Backups.Cron)
					add("backups stored off the replica", settings.Backups.S3.Enabled, "backups on local disk are lost with the pod")
					add("application URL set", settings.Meta.AppURL != "" && !strings.Contains(settings.Meta.AppURL, "localhost"), settings.Meta.AppURL)
				}
			}
			ok := true
			for _, ch := range checks {
				if !ch.OK && (ch.Name == "reachable" || ch.Name == "ready") {
					ok = false
				}
			}
			if err := emit(map[string]any{"ok": ok, "status": st, "checks": checks}); err != nil {
				return err
			}
			if !ok {
				return exitError{ExitUnavailable, "the server is reachable but not ready (see the checks above)"}
			}
			return nil
		},
	}
}

func newBackupCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "backup", Aliases: []string{"backups"}, Short: "Create, list, download, restore and delete backups (pg_dump of both databases plus files)"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List backups",
		RunE: func(cmd *cobra.Command, args []string) error {
			var out []map[string]any
			if err := clientFromFlags().Do(ctx(), http.MethodGet, "/api/backups", nil, nil, &out); err != nil {
				return err
			}
			return emit(out, "key", "size", "modified")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "create [NAME]", Short: "Create a backup now (NAME must end in .zip)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The API answers 204 with no body, so name the backup here to be able to report it.
			name := defaultBackupName(time.Now())
			if len(args) == 1 {
				name = args[0]
			}
			body := map[string]any{"name": name}
			c := clientFromFlags()
			c.HTTP.Timeout = 30 * time.Minute
			if err := c.Do(ctx(), http.MethodPost, "/api/backups", nil, body, nil); err != nil {
				return err
			}
			return emit(map[string]any{"created": true, "name": body["name"]})
		},
	})
	var out string
	dl := &cobra.Command{
		Use: "download KEY", Short: "Download a backup zip", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			c.HTTP.Timeout = 0
			var tok struct {
				Token string `json:"token"`
			}
			if err := c.Do(ctx(), http.MethodPost, "/api/files/token", nil, nil, &tok); err != nil {
				return err
			}
			if out == "" {
				out = filepath.Base(args[0])
			}
			f, err := os.Create(out)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := c.Download(ctx(), "/api/backups/"+url.PathEscape(args[0]), url.Values{"token": {tok.Token}}, f); err != nil {
				return err
			}
			return emit(map[string]any{"downloaded": out})
		},
	}
	dl.Flags().StringVarP(&out, "out", "O", "", "output path")
	cmd.AddCommand(dl)
	var yes bool
	restore := &cobra.Command{
		Use:   "restore KEY",
		Short: "Restore a backup: loads it into a new database, then swaps it in for the whole cluster",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return usageError{"restore replaces the live data of every replica: pass --yes"}
			}
			c := clientFromFlags()
			c.HTTP.Timeout = 0
			if err := c.Do(ctx(), http.MethodPost, "/api/backups/"+url.PathEscape(args[0])+"/restore", nil, nil, nil); err != nil {
				return err
			}
			return emit(map[string]any{"restoring": args[0]})
		},
	}
	restore.Flags().BoolVar(&yes, "yes", false, "confirm")
	cmd.AddCommand(restore)
	var upload string
	up := &cobra.Command{
		Use: "upload FILE", Short: "Upload a backup zip so it can be restored", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			upload = args[0]
			c := clientFromFlags()
			c.HTTP.Timeout = 0
			if _, err := uploadFile(c, "/api/backups/upload", "file", upload); err != nil {
				return err
			}
			return emit(map[string]any{"uploaded": filepath.Base(upload)})
		},
	}
	cmd.AddCommand(up)
	var yesDel bool
	del := &cobra.Command{
		Use: "delete KEY", Short: "Delete a backup", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yesDel {
				return usageError{"pass --yes to delete the backup"}
			}
			return clientFromFlags().Do(ctx(), http.MethodDelete, "/api/backups/"+url.PathEscape(args[0]), nil, nil, nil)
		},
	}
	del.Flags().BoolVar(&yesDel, "yes", false, "confirm")
	cmd.AddCommand(del)
	return cmd
}

func uploadFile(c *client.Client, path, field, file string) ([]byte, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			w, err := mw.CreateFormFile(field, filepath.Base(file))
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, f); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()
	req, err := http.NewRequestWithContext(ctx(), http.MethodPost, c.BaseURL+path, pr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.Token != "" {
		req.Header.Set("Authorization", c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, &client.APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	return raw, nil
}

func newMigrateFromPocketBaseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate-from-pocketbase [STEP] [flags]",
		Short: "Move a PocketBase SQLite database (pb_data/data.db) to burrowDB on PostgreSQL",
		Long: `Move an existing PocketBase app to burrowDB. The SQLite file is only read.

Steps (run in this order, or "all" for schema+copy+indexes+verify):
  preflight  scan the SQLite snapshot for values PostgreSQL refuses (NUL bytes, invalid UTF-8)
  schema     create the PostgreSQL schema from the source collections (indexes deferred)
  copy       copy every table in batches with type conversion; re-run it to continue after an interruption
  indexes    create the deferred indexes, then ANALYZE
  verify     row counts and checksums of the converted source vs the target (proves the load; -tier full for every row)
  apidiff    compare the same records through the old and the new API
  files      copy pb_data/storage to the burrowDB data directory (or use your S3 bucket as is)
  export     the way back: PostgreSQL -> a new SQLite file (see export-to-sqlite)

Flags use a single dash, e.g.:
  burrow migrate-from-pocketbase all -sqlite pb_data/data.db -pg-url "$BURROW_POSTGRES_DIRECT_URL"
` + migrate.Usage,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
				return cmd.Help()
			}
			if args[0] == "files" {
				return copyStorage(args[1:])
			}
			if strings.HasPrefix(args[0], "-") {
				args = append([]string{"all"}, args...)
			}
			server.ApplyEnv()
			return migrateErr(migrate.Run(args))
		},
	}
}

func newExportToSQLiteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "export-to-sqlite -template ORIGINAL.db -out NEW.db [-pg-url DSN] [-data-db NAME]",
		Short: "Export burrowDB back to a PocketBase SQLite file (the way back after a migration)",
		Long: "Writes a new SQLite data.db from the PostgreSQL data database, with the schema of -template\n" +
			"(the original PocketBase data.db, or one made by starting the target PocketBase version on an empty pb_data).\n" +
			"Refuses when PostgreSQL holds data the template has no table or column for.\n" +
			"Stop writes first (scale the API to 0): PostgreSQL is read in one snapshot, so later writes are not in the file.\n" +
			"The file is written as NEW.db.part and renamed to NEW.db only when the export succeeded.",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
				return cmd.Help()
			}
			server.ApplyEnv()
			return migrateErr(migrate.Run(append([]string{"export"}, args...)))
		},
	}
}

// migrateErr maps the migration tool's usage and flag errors to usageError (exit code 2).
func migrateErr(err error) error {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return nil
	case errors.Is(err, migrate.ErrUsage), errors.Is(err, migrate.ErrBadFlags):
		return usageError{err.Error()}
	}
	return err
}

// copyStorage copies a PocketBase storage directory into the burrowDB data directory.
func copyStorage(args []string) error {
	var from, to string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-from", "--from":
			i++
			if i < len(args) {
				from = args[i]
			}
		case "-to", "--to":
			i++
			if i < len(args) {
				to = args[i]
			}
		}
	}
	if from == "" {
		return usageError{"files -from PB_DATA/storage [-to BURROW_DATA_DIR/storage]; with S3 storage, point burrowDB at the same bucket instead"}
	}
	if to == "" {
		dir := os.Getenv("BURROW_DATA_DIR")
		if dir == "" {
			dir = "burrow_data"
		}
		to = filepath.Join(dir, "storage")
	}
	var files, bytes int64
	err := filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		src, err := d.Info()
		if err != nil {
			return err
		}
		if st, err := os.Stat(dst); err == nil && src.Size() == st.Size() && src.ModTime().Equal(st.ModTime()) {
			return nil // already copied by an earlier run (same size and modification time)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		tmp := dst + ".part"
		out, err := os.Create(tmp)
		if err != nil {
			return err
		}
		n, err := io.Copy(out, in)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		files++
		bytes += n
		if err := os.Chtimes(tmp, src.ModTime(), src.ModTime()); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	})
	if err != nil {
		return fmt.Errorf("copy files: %w", err)
	}
	return emit(map[string]any{"from": from, "to": to, "filesCopied": files, "bytesCopied": bytes})
}

// defaultBackupName follows PocketBase's own pattern for backups it names itself.
func defaultBackupName(t time.Time) string {
	return "pb_backup_" + t.UTC().Format("20060102150405") + ".zip"
}
