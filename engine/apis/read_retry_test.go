package apis_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/router"
)

type stateErr struct{ state, msg string }

func (e *stateErr) Error() string    { return e.msg }
func (e *stateErr) SQLState() string { return e.state }

func TestAReadIsRetriedWhileTheDatabaseIsUnavailableAndThenSucceeds(t *testing.T) {
	restore := apis.SetReadRetryBudgetForTest(3 * time.Second)
	defer restore()
	calls := 0
	start := time.Now()
	retries, err := apis.RetryRead(context.Background(), func() error {
		calls++
		if calls < 3 {
			return &stateErr{"57P01", "FATAL: terminating connection due to administrator command"}
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err %v after %d calls, want success on the third", err, calls)
	}
	if retries != 2 {
		t.Fatalf("%d retries reported, want 2", retries)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("two short backoffs took %s", time.Since(start))
	}
}

func TestAReadStopsAtTheBudgetAndKeepsTheError(t *testing.T) {
	restore := apis.SetReadRetryBudgetForTest(400 * time.Millisecond)
	defer restore()
	start := time.Now()
	calls := 0
	boom := &stateErr{"08006", "connection failure"}
	_, err := apis.RetryRead(context.Background(), func() error { calls++; return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want the last error", err)
	}
	if took := time.Since(start); took > 900*time.Millisecond || calls < 2 {
		t.Fatalf("%d calls in %s: want several tries inside about the budget", calls, took)
	}
}

func TestAReadThatAlreadyWaitedForThePoolerIsNotRetried(t *testing.T) {
	calls := 0
	_, err := apis.RetryRead(context.Background(), func() error {
		calls++
		return &stateErr{"08P01", "query_wait_timeout"}
	})
	if err == nil || calls != 1 {
		t.Fatalf("%d calls, err %v: a saturated pooler must be answered, not joined again", calls, err)
	}
}

func TestOnlyUnavailabilityIsRetriedAndTheContextEndsTheWait(t *testing.T) {
	calls := 0
	_, _ = apis.RetryRead(context.Background(), func() error { calls++; return &stateErr{"42703", "column does not exist"} })
	if calls != 1 {
		t.Fatalf("a bad statement was tried %d times", calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	_, _ = apis.RetryRead(ctx, func() error { calls++; return driver.ErrBadConn })
	if calls != 1 {
		t.Fatalf("a cancelled request retried %d times", calls)
	}
}

// With the pool closed (the database gone), a list and a view answer 503, not the 400 and 404 PocketBase gives a failed query.
func TestListAndViewAnswer503WhenThePoolIsClosed(t *testing.T) {
	pooled, direct := os.Getenv("PB_TEST_POSTGRES_URL"), os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if pooled == "" || direct == "" {
		t.Skip("needs Postgres (PB_TEST_POSTGRES_URL and PB_TEST_POSTGRES_DIRECT_URL)")
	}
	restore := apis.SetReadRetryBudgetForTest(300 * time.Millisecond)
	defer restore()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{EncryptionEnv: "pb_test_env", PostgresURL: pooled, PostgresDirectURL: direct})
	if err != nil {
		t.Fatal(err)
	}
	items := core.NewBaseCollection("outage_items")
	items.Fields.Add(&core.TextField{Name: "name"})
	items.ListRule, items.ViewRule = new(string), new(string)
	if err := app.Save(items); err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(items)
	rec.Set("name", "a")
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}
	rtr, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: rtr}, func(*core.ServeEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	mux, err := rtr.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}
	if got := get("/api/collections/outage_items/records"); got != http.StatusOK {
		t.Fatalf("list before the outage: %d", got)
	}
	// prime the collection cache, then take the database away
	for _, db := range []dbx.Builder{app.ConcurrentDB(), app.NonconcurrentDB()} {
		if d, ok := db.(*dbx.DB); ok {
			_ = d.DB().Close()
		}
	}
	if got := get("/api/collections/outage_items/records"); got != http.StatusServiceUnavailable {
		t.Fatalf("list during the outage: %d, want 503", got)
	}
	if got := get("/api/collections/outage_items/records/" + rec.Id); got != http.StatusServiceUnavailable {
		t.Fatalf("view during the outage: %d, want 503 (not 404)", got)
	}
}

// The request log keeps the status the client received. A handler that fails on an unreachable database returns a 400; the router
// answers 503, and the log entry must say 503 (a dashboard on the log would otherwise count phantom 400s).
func TestTheRequestLogRecordsTheStatusTheClientReceived(t *testing.T) {
	pooled, direct := os.Getenv("PB_TEST_POSTGRES_URL"), os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if pooled == "" || direct == "" {
		t.Skip("needs Postgres (PB_TEST_POSTGRES_URL and PB_TEST_POSTGRES_DIRECT_URL)")
	}
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{EncryptionEnv: "pb_test_env", PostgresURL: pooled, PostgresDirectURL: direct})
	if err != nil {
		t.Fatal(err)
	}
	app.Settings().Logs.MaxDays = 5
	app.Settings().Logs.MinLevel = -4
	items := core.NewBaseCollection("logged_items")
	items.Fields.Add(&core.TextField{Name: "name"})
	items.ListRule = new(string)
	if err := app.Save(items); err != nil {
		t.Fatal(err)
	}
	app.OnRecordsListRequest("logged_items").BindFunc(func(e *core.RecordsListRequestEvent) error {
		return router.NewBadRequestError("", &stateErr{"57P01", "FATAL: terminating connection due to administrator command"})
	})
	rt, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: rt}, func(*core.ServeEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	mux, err := rt.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/collections/logged_items/records?marker=status-log-probe", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("response %d, want 503", w.Code)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var logs []*core.Log
		if err := app.LogQuery().All(&logs); err == nil {
			for _, l := range logs {
				if u, _ := l.Data["url"].(string); strings.Contains(u, "status-log-probe") {
					if status, _ := l.Data["status"].(float64); status != 503 {
						t.Fatalf("logged status %v, want 503: %v", l.Data["status"], l.Data)
					}
					return
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	var all []*core.Log
	_ = app.LogQuery().All(&all)
	t.Fatalf("the request was not logged within 20 s; %d log rows in all, first: %v", len(all), func() any {
		if len(all) == 0 {
			return nil
		}
		return []any{all[0].Message, all[0].Data}
	}())
}
