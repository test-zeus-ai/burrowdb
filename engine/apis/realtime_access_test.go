package apis_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
)

// queryLog records the SQL of the read queries that contain match.
type queryLog struct {
	mu      sync.Mutex
	match   string
	queries []string
}

func recordQueries(t testing.TB, app core.App, match string) *queryLog {
	t.Helper()
	db, ok := app.ConcurrentDB().(*dbx.DB)
	if !ok {
		t.Fatal("the app has no *dbx.DB")
	}
	l := &queryLog{match: match}
	old := db.QueryLogFunc
	db.QueryLogFunc = func(ctx context.Context, d time.Duration, q string, rows *sql.Rows, err error) {
		if strings.Contains(q, l.match) {
			l.mu.Lock()
			l.queries = append(l.queries, q)
			l.mu.Unlock()
		}
		if old != nil {
			old(ctx, d, q, rows, err)
		}
	}
	t.Cleanup(func() { db.QueryLogFunc = old })
	return l
}

func (l *queryLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	q := l.queries
	l.queries = nil
	return q
}

type accessWorld struct {
	app   *tests.TestApp
	col   *core.Collection
	users []*core.Record
}

func newAccessWorld(t testing.TB, rule string) *accessWorld {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if _, err := apis.NewRouter(app); err != nil { // binds the realtime events
		t.Fatal(err)
	}
	col := core.NewBaseCollection("access_items")
	col.Fields.Add(&core.TextField{Name: "owner"}, &core.TextField{Name: "status"})
	col.ListRule, col.ViewRule = &rule, &rule
	if err := app.Save(col); err != nil {
		t.Fatal(err)
	}
	users, err := app.FindAllRecords("users")
	if err != nil || len(users) < 2 {
		t.Fatalf("expected at least 2 users, got %d (%v)", len(users), err)
	}
	slices.SortFunc(users, func(a, b *core.Record) int { return strings.Compare(a.Id, b.Id) })
	return &accessWorld{app: app, col: col, users: users}
}

type inbox struct {
	client subscriptions.Client
	mu     sync.Mutex
	got    []string
}

func (w *accessWorld) connect(auth *core.Record, subs ...string) *inbox {
	c := subscriptions.NewDefaultClient()
	c.Subscribe(subs...)
	if auth != nil {
		c.Set(apis.RealtimeClientAuthKey, auth)
	}
	w.app.SubscriptionsBroker().Register(c)
	in := &inbox{client: c}
	ch := c.Channel()
	go func() {
		for m := range ch {
			in.mu.Lock()
			in.got = append(in.got, string(m.Data))
			in.mu.Unlock()
		}
	}()
	return in
}

func (in *inbox) count() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.got)
}

func (w *accessWorld) save(t testing.TB, owner, status string) *core.Record {
	t.Helper()
	r := core.NewRecord(w.col)
	r.Set("owner", owner)
	r.Set("status", status)
	if err := w.app.Save(r); err != nil {
		t.Fatal(err)
	}
	return r
}

const filterOpen = `access_items/*?options={"query":{"filter":"status='open'"}}`
const filterClosed = `access_items/*?options={"query":{"filter":"status='closed'"}}`

func TestRealtimeAccessChecksAreSharedOnlyBetweenEqualSubscribers(t *testing.T) {
	t.Parallel()

	const perGroup = 200 // more than one chunk of clients

	type group struct {
		user   int // index in users, -1 for a guest
		sub    string
		expect int
	}
	scenarios := []struct {
		name       string
		rule       string
		groups     []group
		maxQueries int
	}{
		{"a rule without @request is one query for everyone", `status = "open"`,
			[]group{{-1, "access_items/*", 1}, {0, "access_items/*", 1}, {1, "access_items/*", 1}}, 1},
		{"a denied rule is shared too", `status = "closed"`,
			[]group{{-1, "access_items/*", 0}, {0, "access_items/*", 0}}, 1},
		{"an auth rule is one query per user and never leaks", `owner = @request.auth.id`,
			[]group{{-1, "access_items/*", 0}, {0, "access_items/*", 1}, {1, "access_items/*", 0}}, 3},
		{"an auth relation rule keeps users apart", `@request.auth.name != "" && owner = @request.auth.id`,
			[]group{{0, "access_items/*", 1}, {1, "access_items/*", 0}}, 2},
		{"client filters keep subscriptions apart", `status != ""`,
			[]group{{-1, filterOpen, 1}, {-1, filterClosed, 0}}, 3},
		{"query params used by the rule keep subscriptions apart", `@request.query.k = "yes"`,
			[]group{{-1, `access_items/*?options={"query":{"k":"yes"}}`, 1}, {-1, `access_items/*?options={"query":{"k":"no"}}`, 0}}, 2},
		{"headers used by the rule keep subscriptions apart", `@request.headers.x_k = "yes"`,
			[]group{{-1, `access_items/*?options={"headers":{"X-K":"yes"}}`, 1}, {-1, `access_items/*?options={"headers":{"X-K":"no"}}`, 0}}, 2},
		{"a public rule needs no query", "", []group{{-1, "access_items/*", 1}}, 0},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			w := newAccessWorld(t, s.rule)
			inboxes := make([][]*inbox, len(s.groups))
			for i, g := range s.groups {
				var auth *core.Record
				if g.user >= 0 {
					auth = w.users[g.user]
				}
				for range perGroup {
					inboxes[i] = append(inboxes[i], w.connect(auth, g.sub))
				}
			}

			log := recordQueries(t, w.app, "(1)")
			w.save(t, w.users[0].Id, "open")
			if n := len(log.take()); n > s.maxQueries {
				t.Errorf("expected at most %d access queries, got %d", s.maxQueries, n)
			}

			time.Sleep(200 * time.Millisecond) // messages are sent in the background
			for i, g := range s.groups {
				for _, in := range inboxes[i] {
					if n := in.count(); n != g.expect {
						t.Fatalf("group %d: expected %d events, got %d", i, g.expect, n)
					}
				}
			}
		})
	}
}

// The in-memory auth state of two connections of one user can differ (one is stale): they must not share an answer.
func TestRealtimeAccessChecksSeparateStaleAuthStates(t *testing.T) {
	t.Parallel()
	w := newAccessWorld(t, "@request.auth.verified = true")
	verified, unverified := w.users[0].Clone(), w.users[0].Clone()
	verified.SetVerified(true)
	unverified.SetVerified(false)
	yes, no := w.connect(verified, "access_items/*"), w.connect(unverified, "access_items/*")
	w.save(t, "", "open")
	time.Sleep(200 * time.Millisecond)
	if yes.count() != 1 || no.count() != 0 {
		t.Fatalf("expected 1 and 0 events, got %d and %d", yes.count(), no.count())
	}
}

// An answer is valid for one write only: the next write is checked again.
func TestRealtimeAccessChecksAreNotKeptBetweenWrites(t *testing.T) {
	t.Parallel()
	w := newAccessWorld(t, `status = "open"`)
	in := w.connect(nil, "access_items/*")
	r := w.save(t, "", "open")
	r.Set("status", "closed")
	if err := w.app.Save(r); err != nil {
		t.Fatal(err)
	}
	r.Set("status", "open")
	if err := w.app.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := w.app.Delete(r); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := in.count(); n != 3 { // create, update, delete
		t.Fatalf("expected 3 events, got %d", n)
	}
}

// A filter over a relation is checked with the list rule of the related collection, which can read the request: the same
// filter text can have another answer for another user or other headers.
func TestRealtimeAccessChecksSeparateEqualFiltersWithRelatedRules(t *testing.T) {
	t.Parallel()

	const filter = `"query":{"filter":"parent.name='p'"}`

	for _, s := range []struct {
		name, parentRule string
		allowed, denied  func(w *accessWorld) *inbox
	}{
		{"auth", `owner = @request.auth.id`,
			func(w *accessWorld) *inbox { return w.connect(w.users[0], `access_items/*?options={`+filter+`}`) },
			func(w *accessWorld) *inbox { return w.connect(w.users[1], `access_items/*?options={`+filter+`}`) }},
		{"headers", `@request.headers.x_k = "yes"`,
			func(w *accessWorld) *inbox {
				return w.connect(nil, `access_items/*?options={`+filter+`,"headers":{"X-K":"yes"}}`)
			},
			func(w *accessWorld) *inbox {
				return w.connect(nil, `access_items/*?options={`+filter+`,"headers":{"X-K":"no"}}`)
			}},
	} {
		t.Run(s.name, func(t *testing.T) {
			w := newAccessWorld(t, "")
			parents := core.NewBaseCollection("access_parents")
			parents.Fields.Add(&core.TextField{Name: "owner"}, &core.TextField{Name: "name"})
			parents.ListRule = &s.parentRule
			if err := w.app.Save(parents); err != nil {
				t.Fatal(err)
			}
			w.col.Fields.Add(&core.RelationField{Name: "parent", CollectionId: parents.Id, MaxSelect: 1})
			if err := w.app.Save(w.col); err != nil {
				t.Fatal(err)
			}
			parent := core.NewRecord(parents)
			parent.Set("owner", w.users[0].Id)
			parent.Set("name", "p")
			if err := w.app.Save(parent); err != nil {
				t.Fatal(err)
			}

			var allowed, denied []*inbox
			for range 20 {
				allowed, denied = append(allowed, s.allowed(w)), append(denied, s.denied(w))
			}
			r := core.NewRecord(w.col)
			r.Set("parent", parent.Id)
			if err := w.app.Save(r); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
			for i := range allowed {
				if a, d := allowed[i].count(), denied[i].count(); a != 1 || d != 0 {
					t.Fatalf("expected 1 and 0 events, got %d and %d", a, d)
				}
			}
		})
	}
}

// Record ids are unique within a collection only.
func TestRealtimeAccessChecksSeparateAuthCollections(t *testing.T) {
	t.Parallel()
	w := newAccessWorld(t, `@request.auth.collectionName = "users"`)
	clients, err := w.app.FindCollectionByNameOrId("clients")
	if err != nil {
		t.Fatal(err)
	}
	twin := core.NewRecord(clients)
	twin.Id = w.users[0].Id
	twin.SetEmail(w.users[0].Email())
	twin.SetEmailVisibility(w.users[0].EmailVisibility())
	twin.SetVerified(w.users[0].Verified())
	yes, no := w.connect(w.users[0], "access_items/*"), w.connect(twin, "access_items/*")
	w.save(t, "", "open")
	time.Sleep(200 * time.Millisecond)
	if yes.count() != 1 || no.count() != 0 {
		t.Fatalf("expected 1 and 0 events, got %d and %d", yes.count(), no.count())
	}
}

// The manage rule decides per user who sees a hidden email.
func TestRealtimeAccessChecksKeepHiddenEmailsApart(t *testing.T) {
	t.Parallel()
	w := newAccessWorld(t, "")
	public, manage := "", `owner = @request.auth.id`
	members := core.NewAuthCollection("access_members")
	members.Fields.Add(&core.TextField{Name: "owner"})
	members.ListRule, members.ManageRule = &public, &manage
	if err := w.app.Save(members); err != nil {
		t.Fatal(err)
	}
	manager, other := w.connect(w.users[0], "access_members/*"), w.connect(w.users[1], "access_members/*")
	r := core.NewRecord(members)
	r.Set("owner", w.users[0].Id)
	r.SetEmail("hidden@example.com")
	r.SetRandomPassword()
	if err := w.app.Save(r); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	for _, s := range []struct {
		in   *inbox
		sees bool
	}{{manager, true}, {other, false}} {
		if s.in.count() != 1 {
			t.Fatalf("expected 1 event, got %d", s.in.count())
		}
		if got := strings.Contains(s.in.got[0], "hidden@example.com"); got != s.sees {
			t.Errorf("expected the email to be visible: %v, got %v", s.sees, got)
		}
	}
}

// A failed check is no answer for the others, and they do not queue behind each other.
func TestRealtimeAccessFailuresAreNotShared(t *testing.T) {
	t.Parallel()
	ask := apis.NewRealtimeAccessAnswerForTest()
	if ask(func() (bool, error) { return true, errors.New("no connection") }) {
		t.Fatal("expected a failed check to deny")
	}

	const n = 10
	var started, done sync.WaitGroup
	started.Add(n)
	for range n {
		done.Go(func() {
			ok := ask(func() (bool, error) {
				started.Done()
				started.Wait() // passes only if all the checks run at once
				return true, nil
			})
			if !ok {
				t.Error("expected access")
			}
		})
	}
	finished := make(chan struct{})
	go func() { done.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the checks wait for each other")
	}
}

func BenchmarkRealtimeBroadcast(b *testing.B) {
	for _, bb := range []struct {
		name, rule string
		clients    int
		sub        string
	}{
		{"shared_rule/clients=500", `status = "open"`, 500, "access_items/*"},
		{"auth_rule/clients=500", `owner = @request.auth.id`, 500, "access_items/*"},
		{"not_subscribed/clients=5000", `status = "open"`, 5000, "other_collection_with_a_long_name/*"},
	} {
		b.Run(bb.name, func(b *testing.B) {
			w := newAccessWorld(b, bb.rule)
			for i := range bb.clients {
				w.connect(w.users[i%len(w.users)], bb.sub)
			}
			log := recordQueries(b, w.app, "(1)")
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				w.save(b, fmt.Sprint(i), "open")
			}
			b.ReportMetric(float64(len(log.take()))/float64(b.N), "access-queries/op")
		})
	}
}
