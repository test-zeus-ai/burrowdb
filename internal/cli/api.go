package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"github.com/test-zeus-ai/burrowdb/internal/client"
)

func newAPICmd() *cobra.Command {
	var includeStatus bool
	var query []string
	cmd := &cobra.Command{
		Use:   "api METHOD PATH [JSON|FILE|-]",
		Short: "Send any request to the REST API with the stored login (like `gh api`)",
		Example: "  burrow api GET /api/collections/posts/records -q filter='published=true'\n" +
			"  burrow api PATCH /api/collections/posts/records/abc123 '{\"title\":\"new\"}'",
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			method := strings.ToUpper(args[0])
			path := args[1]
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			var body any
			if len(args) == 3 {
				b, err := jsonArg(args[2])
				if err != nil {
					return err
				}
				body = b
			}
			q := url.Values{}
			for _, kv := range query {
				k, v, _ := strings.Cut(kv, "=")
				q.Add(k, v)
			}
			var raw json.RawMessage
			err := clientFromFlags().Do(ctx(), method, path, q, body, &raw)
			if includeStatus {
				st := http.StatusOK
				var api *client.APIError
				if errors.As(err, &api) {
					st = api.Status
					raw, _ = json.Marshal(api)
				} else if err != nil {
					return err
				}
				var v any
				_ = json.Unmarshal(raw, &v)
				return printJSONCompact(map[string]any{"status": st, "body": v})
			}
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				return nil
			}
			return emitRaw(raw)
		},
	}
	cmd.Flags().BoolVarP(&includeStatus, "include-status", "i", false, `print {"status":N,"body":...} and exit 0 for any HTTP status`)
	cmd.Flags().StringArrayVarP(&query, "query", "q", nil, "query parameter key=value (repeatable)")
	return cmd
}
