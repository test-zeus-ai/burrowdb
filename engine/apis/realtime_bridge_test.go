package apis_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
)

// Two replicas on one database, the way production runs: each has its own app, router, SSE clients and LISTEN loops, and the
// two share the data DB (the _realtime* tables and the NOTIFY channels live there). Needs Postgres (PB_TEST_POSTGRES_URL
// and PB_TEST_POSTGRES_DIRECT_URL, see scripts/pg-test/env.sh).

type replica struct {
	app core.App
	srv *httptest.Server
}

type bridgeWorld struct {
	t    *testing.T
	a, b *replica
	su   string // a superuser token
	dsn  string // direct DSN of the shared data database
}

func newBridgeWorld(t *testing.T) *bridgeWorld {
	t.Helper()
	pooled, direct := os.Getenv("PB_TEST_POSTGRES_URL"), os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if pooled == "" || direct == "" {
		t.Skip("needs Postgres (PB_TEST_POSTGRES_URL and PB_TEST_POSTGRES_DIRECT_URL)")
	}
	restore := apis.SetBridgeTimingForTest(300*time.Millisecond, 2*time.Second, 300*time.Millisecond, 500*time.Millisecond)
	t.Cleanup(restore)

	a, err := tests.NewTestAppWithConfig(core.BaseAppConfig{
		EncryptionEnv: "pb_test_env", PostgresURL: pooled, PostgresDirectURL: direct, IsRealtimeBridge: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	items := core.NewBaseCollection("items")
	items.Fields.Add(&core.TextField{Name: "name", Max: 200000})
	items.ListRule, items.ViewRule = new(string), new(string)
	if err := a.Save(items); err != nil {
		t.Fatal(err)
	}
	superusers, _ := a.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	su := core.NewRecord(superusers)
	su.SetEmail("bridge@example.com")
	su.SetPassword("bridge-password-1234")
	if err := a.Save(su); err != nil {
		t.Fatal(err)
	}
	token, _ := su.NewAuthToken()

	b := core.NewBaseApp(core.BaseAppConfig{
		DataDir: t.TempDir(), EncryptionEnv: "pb_test_env", PostgresURL: pooled, PostgresDirectURL: direct,
		PostgresDataDB: a.PostgresDataDB(), PostgresAuxDB: a.PostgresAuxDB(), IsRealtimeBridge: true,
	})
	if err := b.Bootstrap(); err != nil {
		t.Fatal(err)
	}

	u, _ := url.Parse(direct)
	u.Path = a.PostgresDataDB()
	w := &bridgeWorld{t: t, su: token, dsn: u.String()}
	// name each replica's LISTEN sessions, so a test can cut one replica's and leave the other's
	a.Store().Set(core.PostgresDirectDSNStoreKey, w.dsn+"&application_name=replica_a")
	b.Store().Set(core.PostgresDirectDSNStoreKey, w.dsn+"&application_name=replica_b")
	w.a, w.b = serveReplica(t, a), serveReplica(t, b)
	t.Cleanup(func() {
		w.a.srv.Close()
		w.b.srv.Close()
		_ = b.ResetBootstrapState()
		a.Cleanup()
	})
	// both replicas know each other before the test starts
	w.eventually("both replicas registered", 10*time.Second, func() bool {
		var n int
		return a.DB().NewQuery(`SELECT count(*) FROM "_realtimeChannels"`).Row(&n) == nil && n == 2
	})
	return w
}

func serveReplica(t *testing.T, app core.App) *replica {
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}, func(*core.ServeEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	return &replica{app: app, srv: httptest.NewServer(mux)}
}

func (w *bridgeWorld) eventually(what string, d time.Duration, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	w.t.Fatalf("timed out waiting for: %s", what)
}

// sseClient is a browser tab connected to one replica.
type sseClient struct {
	id     string
	events chan sseEvent
	cancel context.CancelFunc
}

type sseEvent struct{ Name, Data string }

func connectSSE(t *testing.T, r *replica) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.srv.URL+"/api/realtime", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	c := &sseClient{events: make(chan sseEvent, 4096), cancel: cancel}
	ready := make(chan struct{})
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		var name, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			case line == "":
				if name == "PB_CONNECT" && c.id == "" {
					var d struct{ ClientId string }
					_ = json.Unmarshal([]byte(data), &d)
					c.id = d.ClientId
					close(ready)
				} else if name != "" {
					select {
					case c.events <- sseEvent{name, data}:
					default:
					}
				}
				name, data = "", ""
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("no PB_CONNECT")
	}
	return c
}

// subscribeVia posts the client's subscriptions to replica r, which need not be the one the client is connected to.
func (w *bridgeWorld) subscribeVia(r *replica, c *sseClient, auth string, subs ...string) {
	w.t.Helper()
	body, _ := json.Marshal(map[string]any{"clientId": c.id, "subscriptions": subs})
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/api/realtime", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		w.t.Fatalf("subscribe: %d", resp.StatusCode)
	}
}

func (w *bridgeWorld) newItem(r *replica, name string) *core.Record {
	w.t.Helper()
	col, _ := r.app.FindCachedCollectionByNameOrId("items")
	rec := core.NewRecord(col)
	rec.Set("name", name)
	if err := r.app.Save(rec); err != nil {
		w.t.Fatal(err)
	}
	return rec
}

func (c *sseClient) next(t *testing.T, name string, within time.Duration) sseEvent {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-c.events:
			if e.Name == name {
				return e
			}
		case <-deadline:
			t.Fatalf("no %q event within %s", name, within)
			return sseEvent{}
		}
	}
}

// A tab connected to replica A whose subscribe request landed on replica B gets the events of records written on B, and on A.
func TestRecordEventsCrossReplicasAndASubscribeOnTheOtherReplicaIsHonoured(t *testing.T) {
	w := newBridgeWorld(t)
	tab := connectSSE(t, w.a)
	w.eventually("B knows the tab", 10*time.Second, func() bool { _, err := w.b.app.SubscriptionsBroker().ClientById(tab.id); return err == nil })
	w.subscribeVia(w.b, tab, "", "items")
	w.eventually("A's tab has the subscription", 10*time.Second, func() bool {
		c, err := w.a.app.SubscriptionsBroker().ClientById(tab.id)
		return err == nil && c.HasSubscription("items")
	})

	rec := w.newItem(w.b, "written on b")
	ev := tab.next(t, "items", 10*time.Second)
	if !strings.Contains(ev.Data, rec.Id) {
		t.Fatalf("event for another record: %s", ev.Data)
	}
	rec = w.newItem(w.a, "written on a")
	if ev = tab.next(t, "items", 10*time.Second); !strings.Contains(ev.Data, rec.Id) {
		t.Fatalf("event for another record: %s", ev.Data)
	}
}

// A payload past what NOTIFY carries (7,000 bytes) is parked in the overflow table, in a batch as well.
func TestALargeRecordEventCrossesReplicasIntact(t *testing.T) {
	w := newBridgeWorld(t)
	tab := connectSSE(t, w.a)
	w.eventually("B knows the tab", 10*time.Second, func() bool { _, err := w.b.app.SubscriptionsBroker().ClientById(tab.id); return err == nil })
	w.subscribeVia(w.b, tab, "", "items")
	w.eventually("subscribed", 10*time.Second, func() bool {
		c, err := w.b.app.SubscriptionsBroker().ClientById(tab.id)
		return err == nil && c.HasSubscription("items")
	})
	big := strings.Repeat("x", 40000)
	w.newItem(w.b, big)
	ev := tab.next(t, "items", 10*time.Second)
	if !strings.Contains(ev.Data, big) {
		t.Fatalf("the large payload arrived cut or changed (%d bytes)", len(ev.Data))
	}
}

// A LISTEN that is cut and reconnects must not forget the clients homed on the other replica, including the ones whose last
// subscribe request landed here. Only B's LISTEN is cut: A does not re-announce, so what B keeps after its own reload is
// what it loaded from the shared table.
func TestAListenReconnectKeepsTheRemoteClients(t *testing.T) {
	w := newBridgeWorld(t)
	tab := connectSSE(t, w.a)
	w.eventually("B knows the tab", 10*time.Second, func() bool { _, err := w.b.app.SubscriptionsBroker().ClientById(tab.id); return err == nil })
	w.subscribeVia(w.b, tab, "", "items") // the row's updatedByChannelId is B's
	w.eventually("subscribed", 10*time.Second, func() bool {
		c, err := w.b.app.SubscriptionsBroker().ClientById(tab.id)
		return err == nil && c.HasSubscription("items")
	})

	conn, err := pgx.Connect(context.Background(), w.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	killed := 0
	for i := 0; i < 3; i++ { // cut B's LISTEN sessions only, a few times: A does not re-announce its clients meanwhile
		rows, err := conn.Query(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'replica_b' AND query ILIKE 'LISTEN %'`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			killed++
		}
		rows.Close()
		time.Sleep(1500 * time.Millisecond)
	}
	if killed == 0 {
		t.Fatal("found no LISTEN session to cut")
	}
	rec := w.newItem(w.b, "after the reconnect")
	ev := tab.next(t, "items", 15*time.Second)
	if !strings.Contains(ev.Data, rec.Id) {
		t.Fatalf("event for another record: %s", ev.Data)
	}
}

// A replica whose heartbeat lapsed lost its channel and clients to the others; it announces its clients again when it comes back.
func TestAReplicaWhoseHeartbeatLapsedAnnouncesItsClientsAgain(t *testing.T) {
	w := newBridgeWorld(t)
	tab := connectSSE(t, w.a)
	w.eventually("B knows the tab", 10*time.Second, func() bool { _, err := w.b.app.SubscriptionsBroker().ClientById(tab.id); return err == nil })
	w.subscribeVia(w.a, tab, "", "items")
	w.eventually("subscribed on B", 10*time.Second, func() bool {
		c, err := w.b.app.SubscriptionsBroker().ClientById(tab.id)
		return err == nil && c.HasSubscription("items")
	})

	// B (or any replica) decided A was gone and removed its channel and clients, as its heartbeat does after a lapse
	aChannel := ""
	if err := w.a.app.DB().NewQuery(`SELECT "channelId" FROM "_realtimeClients" WHERE "clientId" = {:id}`).Bind(dbx.Params{"id": tab.id}).Row(&aChannel); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.app.DB().NewQuery(`
		WITH c AS (DELETE FROM "_realtimeClients" WHERE "channelId" = {:c}),
		     ch AS (DELETE FROM "_realtimeChannels" WHERE "channelId" = {:c} RETURNING "channelId")
		SELECT pg_notify('shared_bridge_channel', 'subscription_channel_offline|' || "channelId") FROM ch`).Bind(dbx.Params{"c": aChannel}).Execute(); err != nil {
		t.Fatal(err)
	}
	// A is alive: its next heartbeat inserts the channel again and announces the tab (it may also hear the notice itself)
	w.eventually("the tab is on record again", 10*time.Second, func() bool {
		var n int
		return w.a.app.DB().NewQuery(`SELECT count(*) FROM "_realtimeClients" WHERE "clientId" = {:id}`).Bind(dbx.Params{"id": tab.id}).Row(&n) == nil && n == 1
	})
	w.eventually("B has the tab again", 10*time.Second, func() bool {
		c, err := w.b.app.SubscriptionsBroker().ClientById(tab.id)
		return err == nil && c.HasSubscription("items")
	})
	if _, err := w.a.app.SubscriptionsBroker().ClientById(tab.id); err != nil {
		t.Fatal("A dropped its own client when it heard that it was offline")
	}
	rec := w.newItem(w.b, "after the lapse")
	if ev := tab.next(t, "items", 10*time.Second); !strings.Contains(ev.Data, rec.Id) {
		t.Fatalf("event for another record: %s", ev.Data)
	}
}

// A browser that never reads must not hold back the others: delivery to it is bounded, and it is discarded.
func TestASlowClientDoesNotStallTheListener(t *testing.T) {
	w := newBridgeWorld(t)
	good := connectSSE(t, w.a)

	// a local client that never reads its channel, registered on A and announced to B
	bridge := w.a.app.Store().Get(apis.RealtimeBridgeInstanceKey).(apis.IRealtimeBridge)
	slow := apis.NewBridgedClient(bridge)
	slow.Subscribe("items")
	w.a.app.SubscriptionsBroker().Register(slow)
	slow.BroadcastChanges()

	w.eventually("B knows both", 10*time.Second, func() bool {
		_, e1 := w.b.app.SubscriptionsBroker().ClientById(good.id)
		_, e2 := w.b.app.SubscriptionsBroker().ClientById(slow.Id())
		return e1 == nil && e2 == nil
	})
	w.subscribeVia(w.b, good, "", "items")
	w.eventually("subscribed", 10*time.Second, func() bool {
		c, err := w.b.app.SubscriptionsBroker().ClientById(good.id)
		return err == nil && c.HasSubscription("items")
	})

	const n = 400 // more than a client's queue holds
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); w.newItem(w.b, fmt.Sprintf("burst %d", i)) }(i)
	}
	wg.Wait()
	got := 0
	deadline := time.After(30 * time.Second)
	for got < n {
		select {
		case e := <-good.events:
			if e.Name == "items" {
				got++
			}
		case <-deadline:
			t.Fatalf("the healthy client got %d of %d events: one slow client held the listener", got, n)
		}
	}
	w.eventually("the slow client was discarded", 10*time.Second, func() bool { return slow.IsDiscarded() })
	_ = subscriptions.Message{}
}

// The notifications every role that can LISTEN receives must not carry the auth record (password hash, token key).
func TestNotificationsDoNotCarryTheAuthRecord(t *testing.T) {
	w := newBridgeWorld(t)
	conn, err := pgx.Connect(context.Background(), w.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), `LISTEN shared_bridge_channel`); err != nil {
		t.Fatal(err)
	}
	var payloads []string
	var mu sync.Mutex
	go func() {
		for {
			n, err := conn.WaitForNotification(context.Background())
			if err != nil {
				return
			}
			mu.Lock()
			payloads = append(payloads, n.Payload)
			mu.Unlock()
		}
	}()

	tab := connectSSE(t, w.a)
	w.subscribeVia(w.a, tab, w.su, "items") // an authenticated subscribe
	var hash string
	if err := w.a.app.DB().NewQuery(`SELECT "password" FROM "_superusers" WHERE email = 'bridge@example.com'`).Row(&hash); err != nil || hash == "" {
		t.Fatalf("no password hash to look for: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	seen := false
	for _, p := range payloads {
		if strings.HasPrefix(p, "subscription_upsert|") || strings.HasPrefix(p, "@ovf:") {
			seen = true
		}
		if strings.Contains(p, hash) || strings.Contains(p, "tokenKey") || strings.Contains(p, "bridge@example.com") {
			t.Fatalf("a notification carries the auth record: %.200s", p)
		}
	}
	if !seen {
		t.Fatal("saw no subscription notification at all")
	}
}

// The defaults bound how long a dead replica's clients stay in the shared tables, and leave room for a slow beat: a live
// replica must survive three missed heartbeats, and the beat interval is short enough that a ghost client is gone in under half a minute.
func TestHeartbeatDefaultsBoundTheLifeOfADeadReplicasClients(t *testing.T) {
	beat, validFor := apis.RealtimeHeartbeatEvery, apis.RealtimeChannelValidFor
	if beat > 5*time.Second {
		t.Fatalf("heartbeat %s: a ghost client would live too long", beat)
	}
	if validFor < 4*beat {
		t.Fatalf("validFor %s is under four beats of %s: a live replica would not survive three missed beats", validFor, beat)
	}
	if validFor <= 15*time.Second {
		t.Fatalf("validFor %s must exceed pgbouncer's query_wait_timeout (15 s), the slowest a beat can be", validFor)
	}
	if validFor+beat > 30*time.Second {
		t.Fatalf("a ghost client would stay %s after the last beat, want at most 30 s", validFor+beat)
	}
}
