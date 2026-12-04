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
		case api.Status >= 500:
			return ExitUnavailable
		}
	}
	var ue usageError
	if errors.As(err, &ue) {
		return ExitUsage
	}
	if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
		return ExitUnavailable
	}
	return ExitError
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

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
	return root.Execute()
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
	fmt.Println(strings.Join(columns, "\t"))
	for _, it := range items {
		row := make([]string, len(columns))
		for i, c := range columns {
			row[i] = fmt.Sprint(it[c])
			if len(row[i]) > 60 {
				row[i] = row[i][:57] + "..."
			}
		}
		fmt.Println(strings.Join(row, "\t"))
	}
	return nil
}
