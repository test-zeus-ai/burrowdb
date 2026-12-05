package cli

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	burrowdb "github.com/test-zeus-ai/burrowdb"
	"github.com/test-zeus-ai/burrowdb/internal/mcp"
	"github.com/test-zeus-ai/burrowdb/internal/server"
)

func newMCPCmd() *cobra.Command {
	var readOnly, allowSQL, allowSystem bool
	var listen string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the MCP server for agents (stdio by default, or streamable HTTP with --listen)",
		Long: "Serves burrowDB tools over the Model Context Protocol. It uses the same server URL and token as the\n" +
			"other commands (--url/--token, BURROW_URL/BURROW_TOKEN, or `burrow login`). Writes need confirm=true;\n" +
			"--read-only leaves them out.\n\n" +
			"confirm=true is set by the agent itself, so it is not a security control: the real gate is your MCP host\n" +
			"asking you before each tool call, and the token. Prefer a dedicated user token with only the API rules\n" +
			"the agent needs over a superuser token. The raw SQL tool needs --allow-sql, and writes to system\n" +
			"collections (_superusers and other names starting with \"_\") need --allow-system-collections.",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := clientFromFlags()
			srv := mcp.New(c, mcp.Options{ReadOnly: readOnly, Version: server.Version,
				AllowSQL: allowSQL, AllowSystemCollections: allowSystem})
			cx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			if listen == "" {
				return srv.Run(cx, &sdk.StdioTransport{})
			}
			h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil)
			hs := &http.Server{Addr: listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}
			go func() {
				<-cx.Done()
				sh, c2 := context.WithTimeout(context.Background(), 5*time.Second)
				defer c2()
				_ = hs.Shutdown(sh)
			}()
			fmt.Fprintf(os.Stderr, "burrowDB MCP on http://%s (target %s)\n", listen, c.BaseURL)
			if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "only register tools that read")
	cmd.Flags().BoolVar(&allowSQL, "allow-sql", false, "register the sql tool (any SQL through the superuser console; ignored with --read-only)")
	cmd.Flags().BoolVar(&allowSystem, "allow-system-collections", false, "let write tools change system collections such as _superusers")
	cmd.Flags().StringVar(&listen, "listen", "", "serve streamable HTTP on this address (e.g. 127.0.0.1:8765) instead of stdio")
	return cmd
}

func newSkillsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "skills", Short: "Agent skills shipped with burrowDB (Claude Code, Codex, Cursor and others)"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List the bundled skills",
		RunE: func(cmd *cobra.Command, args []string) error {
			sk, err := bundledSkills()
			if err != nil {
				return err
			}
			return emit(sk, "name", "description")
		},
	})
	var dir string
	var force bool
	install := &cobra.Command{
		Use:   "install [NAME...]",
		Short: "Copy skills into a skills directory (default ~/.claude/skills)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}
				dir = filepath.Join(home, ".claude", "skills")
			}
			want := map[string]bool{}
			for _, a := range args {
				want[a] = true
			}
			sk, err := bundledSkills()
			if err != nil {
				return err
			}
			var done []string
			for _, s := range sk {
				name := s["name"]
				if len(want) > 0 && !want[name] {
					continue
				}
				dst := filepath.Join(dir, name)
				if _, err := os.Lstat(dst); err == nil {
					if !force {
						return usageError{dst + " exists: pass --force to replace it"}
					}
					// Replace, not overlay: remove the old skill first. RemoveAll removes a
					// symlink itself and never follows it.
					if err := os.RemoveAll(dst); err != nil {
						return err
					}
				}
				if err := copyEmbedded(burrowdb.Skills, "skills/"+name, dst); err != nil {
					return err
				}
				done = append(done, dst)
			}
			return emit(map[string]any{"installed": done})
		},
	}
	install.Flags().StringVar(&dir, "dir", "", "target skills directory")
	install.Flags().BoolVar(&force, "force", false, "replace skills already there")
	cmd.AddCommand(install)
	return cmd
}

// bundledSkills reads name and description from each embedded SKILL.md front matter.
func bundledSkills() ([]map[string]string, error) {
	entries, err := fs.ReadDir(burrowdb.Skills, "skills")
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(burrowdb.Skills, "skills/"+e.Name()+"/SKILL.md")
		if err != nil {
			continue
		}
		m := map[string]string{"name": e.Name()}
		if parts := strings.SplitN(string(raw), "---", 3); len(parts) == 3 {
			for _, line := range strings.Split(parts[1], "\n") {
				k, v, ok := strings.Cut(line, ":")
				if ok && strings.TrimSpace(k) == "description" {
					m["description"] = strings.TrimSpace(v)
				}
			}
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"] < out[j]["name"] })
	return out, nil
}

// copyEmbedded writes the tree under root of fsys to dst.
func copyEmbedded(fsys fs.FS, root, dst string) error {
	return fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		return os.WriteFile(target, b, mode)
	})
}
