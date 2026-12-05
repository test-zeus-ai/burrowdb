// Package cli is the burrow command line: server pass-through, data client, deploy, MCP and skills.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/test-zeus-ai/burrowdb/internal/client"
	"github.com/test-zeus-ai/burrowdb/internal/server"
)

// Exit codes are stable so scripts and agents can branch on them.
const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitAuth        = 3 // 401/403
	ExitNotFound    = 4 // 404
	ExitConflict    = 5 // 409/412
	ExitBadInput    = 6 // 400
	ExitUnavailable = 7 // 5xx or unreachable
)

type globalFlags struct {
	url    string
	token  string
	output string
}

var gf globalFlags

// ExitCode maps an error to the process exit code.
func ExitCode(err error) int {
	var api *client.APIError
	if errors.As(err, &api) {
		switch {
		case api.Status == 401 || api.Status == 403:
			return ExitAuth
		case api.Status == 404:
			return ExitNotFound
		case api.Status == 409 || api.Status == 412:
			return ExitConflict
		case api.Status == 400:
			return ExitBadInput
		case api.Status == 429 || api.Status >= 500:
			return ExitUnavailable
		}
	}
	var ue usageError
	if errors.As(err, &ue) {
		return ExitUsage
	}
	var pe *client.PathError
	if errors.As(err, &pe) {
		return ExitUsage
	}
	var ee exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
		return ExitUnavailable
	}
	return ExitError
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

// exitError carries an explicit exit code (for example doctor reporting a server that is not ready).
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

// cobraUsagePrefixes are the starts of the errors cobra and pflag return for bad command lines.
var cobraUsagePrefixes = []string{
	"unknown command", "unknown flag", "unknown shorthand flag", "flag needs an argument",
	"invalid argument", "bad flag syntax", "required flag", "accepts ", "requires at least",
	"requires at most", "requires exactly", "received ", "if any flags in the group",
}

// asUsage turns cobra's command-line errors into usageError so they exit with ExitUsage.
func asUsage(err error) error {
	if err == nil {
		return nil
	}
	var ue usageError
	if errors.As(err, &ue) {
		return err
	}
	for _, p := range cobraUsagePrefixes {
		if strings.HasPrefix(err.Error(), p) {
			return usageError{err.Error()}
		}
	}
	return err
}

// wrapArgs makes every command's positional-argument validation return usageError.
func wrapArgs(c *cobra.Command) {
	if c.Args != nil {
		orig := c.Args
		c.Args = func(cmd *cobra.Command, args []string) error {
			if err := orig(cmd, args); err != nil {
				return usageError{err.Error()}
			}
			return nil
		}
	}
	for _, sub := range c.Commands() {
		wrapArgs(sub)
	}
}

// engineCommands are handed to the PocketBase engine unchanged.
var engineCommands = map[string]string{
	"serve":     "Start the server (PocketBase API, dashboard and realtime on PostgreSQL)",
	"migrate":   "Apply migrations once for the cluster (`migrate` or `migrate up`), or create/down/history-sync",
	"superuser": "Create, update or delete superusers (superuser upsert EMAIL PASS)",
}

// Execute runs the CLI with args (without the binary name).
func Execute(args []string) error {
	if len(args) > 0 {
		if _, ok := engineCommands[args[0]]; ok {
			return server.RunEngine(args)
		}
	}
	root := newRoot()
	root.SetArgs(args)
	return asUsage(root.Execute())
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "burrow",
		Short:         "burrowDB: PocketBase on PostgreSQL, horizontally scalable, deployable anywhere",
		Long:          "burrowDB runs PocketBase on vanilla PostgreSQL with many replicas.\nBuilt on PocketBase (pocketbase.io) and the PostgreSQL port in fondoger/pocketbase.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       server.Version,
	}
	root.PersistentFlags().StringVar(&gf.url, "url", "", "server URL (default $BURROW_URL, the last login, or "+client.DefaultURL+")")
	root.PersistentFlags().StringVar(&gf.token, "token", "", "auth token (default $BURROW_TOKEN or the stored login)")
	root.PersistentFlags().StringVarP(&gf.output, "output", "o", "", "output format: json or table (default json when not a terminal)")

	for name, short := range engineCommands {
		root.AddCommand(&cobra.Command{
			Use:                name,
			Short:              short,
			DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				return server.RunEngine(append([]string{cmd.Name()}, args...))
			},
		})
	}

	root.AddCommand(
		newLoginCmd(), newLogoutCmd(), newStatusCmd(), newDoctorCmd(),
		newCollectionsCmd(), newRecordsCmd(), newFilesCmd(), newRealtimeCmd(),
		newBackupCmd(), newSQLCmd(), newLogsCmd(), newSettingsCmd(),
		newUpCmd(), newDownCmd(), newMCPCmd(), newSkillsCmd(),
		newMigrateFromPocketBaseCmd(), newExportToSQLiteCmd(), newAPICmd(),
	)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err.Error()} })
	wrapArgs(root)
	return root
}

func clientFromFlags() *client.Client {
	u, t := client.Resolve(gf.url, gf.token)
	return client.New(u, t)
}

func ctx() context.Context { return context.Background() }

// printJSON writes v as indented JSON.
func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printJSONCompact(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func wantTable() bool {
	switch gf.output {
	case "table":
		return true
	case "json":
		return false
	}
	return isTerminal()
}

// emit prints a value; lists of objects print as a table when asked for (or on a terminal).
func emit(v any, columns ...string) error {
	if !wantTable() || len(columns) == 0 {
		return printJSON(os.Stdout, v)
	}
	raw, _ := json.Marshal(v)
	var page struct {
		Items []map[string]any `json:"items"`
	}
	var items []map[string]any
	if json.Unmarshal(raw, &page) == nil && page.Items != nil {
		items = page.Items
	} else if json.Unmarshal(raw, &items) != nil {
		return printJSON(os.Stdout, v)
	}
	columns = presentColumns(items, columns)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(columns, "\t"))
	for _, it := range items {
		row := make([]string, len(columns))
		for i, c := range columns {
			if it[c] != nil {
				row[i] = fmt.Sprint(it[c])
			}
			if len(row[i]) > 60 {
				row[i] = row[i][:57] + "..."
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	return tw.Flush()
}

// presentColumns drops the columns that no row has (a collection without the created/updated fields, say),
// so the table does not fill up with empty cells. With no rows, every column stays as a header.
func presentColumns(items []map[string]any, columns []string) []string {
	if len(items) == 0 {
		return columns
	}
	out := make([]string, 0, len(columns))
	for _, c := range columns {
		for _, it := range items {
			if _, ok := it[c]; ok {
				out = append(out, c)
				break
			}
		}
	}
	if len(out) == 0 {
		return columns
	}
	return out
}
