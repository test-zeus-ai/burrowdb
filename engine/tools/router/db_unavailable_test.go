package router_test

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/pocketbase/pocketbase/tools/router"
)

type pgErr struct{ state, msg string }

func (e *pgErr) Error() string    { return e.msg + " (SQLSTATE " + e.state + ")" }
func (e *pgErr) SQLState() string { return e.state }

func TestToApiErrorAnswers503WhenTheDatabaseIsUnavailable(t *testing.T) {
	wrapped := func(inner error) error { return router.NewBadRequestError("", inner) }
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"admin shutdown in a 400", wrapped(&pgErr{"57P01", "FATAL: terminating connection due to administrator command"}), 503},
		{"crash shutdown", wrapped(&pgErr{"57P02", "crash"}), 503},
		{"starting up", wrapped(&pgErr{"57P03", "the database system is starting up"}), 503},
		{"pgbouncer login failing", wrapped(&pgErr{"08P01", "FATAL: server login has been failing, cached error: connect failed (server_login_retry)"}), 503},
		{"query wait timeout", wrapped(&pgErr{"08P01", "query_wait_timeout"}), 503},
		{"too many connections", wrapped(&pgErr{"53300", "too many clients already"}), 503},
		{"bad connection in a 404", router.NewNotFoundError("", driver.ErrBadConn), 503},
		{"closed pool, bare error", fmt.Errorf("find: %w", errors.New("sql: database is closed")), 503},
		{"pgx cannot connect, bare", errors.New("failed to connect to `host=db user=app database=pb`: dial error (dial tcp 10.0.0.1:5432: connect: connection refused)"), 503},
		// What it must leave alone
		{"statement timeout is the query's own", wrapped(&pgErr{"57014", "canceling statement due to statement timeout"}), 400},
		{"unique violation", wrapped(&pgErr{"23505", "duplicate key"}), 400},
		{"bad filter column", wrapped(&pgErr{"42703", `column "x" does not exist`}), 400},
		{"a forbidden stays forbidden", router.NewForbiddenError("", driver.ErrBadConn), 403},
		{"rate limited stays", router.NewTooManyRequestsError("", driver.ErrBadConn), 429},
		{"plain validation", errors.New("name is required"), 400},
		// Network words that are not the database: a truncated request body, a client that hung up, a call to another service
		{"truncated request body", wrapped(errors.New("unexpected EOF")), 400},
		{"client reset the connection", wrapped(errors.New("read tcp 10.0.0.2:8090->10.0.0.9:51000: connection reset by peer")), 400},
		{"broken pipe to the client", wrapped(errors.New("write tcp 10.0.0.2:8090->10.0.0.9:51000: write: broken pipe")), 400},
		{"another service refused", wrapped(errors.New("Post \"http://hatchet:7070\": dial tcp 10.0.0.5:7070: connect: connection refused")), 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := router.ToApiError(c.err)
			if got.Status != c.want {
				t.Fatalf("status %d, want %d (%v)", got.Status, c.want, c.err)
			}
			if c.want == http.StatusServiceUnavailable && got.Message != "The database is temporarily unavailable. Retry the request." {
				t.Fatalf("message %q", got.Message)
			}
		})
	}
}

func TestSaturationIsNotRetried(t *testing.T) {
	if !router.IsDatabaseSaturated(&pgErr{"08P01", "query_wait_timeout"}) || !router.IsDatabaseSaturated(&pgErr{"53300", "too many clients"}) {
		t.Fatal("the pooler's queue wait and too many clients are saturation")
	}
	if router.IsDatabaseSaturated(&pgErr{"57P01", "terminating"}) {
		t.Fatal("a restart is not saturation")
	}
}
