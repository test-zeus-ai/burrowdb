//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/test-zeus-ai/burrowdb/internal/client"
)

// TestCluster runs the scenarios in order: the later ones restart containers.
func TestCluster(t *testing.T) {
	s := loadStack(t)
	s.waitReady(t, time.Minute)
	su := s.superuser(t)
	ctx := context.Background()
	notes := uniq("e2e_notes")

	t.Run("auth and API rules", func(t *testing.T) {
		var users map[string]any
		if err := su.Do(ctx, http.MethodGet, "/api/collections/users", nil, nil, &users); err != nil {
			t.Fatalf("default users collection: %v", err)
		}
		col := map[string]any{
			"name": notes, "type": "base",
			"listRule":   "owner = @request.auth.id",
			"viewRule":   "owner = @request.auth.id",
			"createRule": "@request.auth.id != '' && owner = @request.auth.id",
			"updateRule": "owner = @request.auth.id",
			"deleteRule": "owner = @request.auth.id",
			"fields": []map[string]any{
				{"name": "title", "type": "text", "required": true},
				{"name": "owner", "type": "relation", "collectionId": users["id"], "maxSelect": 1, "required": true},
				{"name": "att", "type": "file", "maxSelect": 1, "maxSize": 5 << 20},
				{"name": "updated", "type": "autodate", "onCreate": true, "onUpdate": true},
			},
		}
		if err := su.Do(ctx, http.MethodPost, "/api/collections", nil, col, nil); err != nil {
			t.Fatal(err)
		}
		alice := signUp(t, s, "alice")
		bob := signUp(t, s, "bob")
		var rec map[string]any
		if err := alice.c.Do(ctx, http.MethodPost, "/api/collections/"+notes+"/records", nil,
			map[string]any{"title": "alice's", "owner": alice.id}, &rec); err != nil {
			t.Fatalf("owner create: %v", err)
		}
		var page struct {
			TotalItems int `json:"totalItems"`
		}
		if err := bob.c.Do(ctx, http.MethodGet, "/api/collections/"+notes+"/records", nil, nil, &page); err != nil || page.TotalItems != 0 {
			t.Fatalf("bob must see none of alice's notes: %v %d", err, page.TotalItems)
		}
		if err := bob.c.Do(ctx, http.MethodPatch, "/api/collections/"+notes+"/records/"+rec["id"].(string), nil, map[string]any{"title": "x"}, nil); err == nil {
			t.Fatal("bob updated alice's note")
		}
		anon := client.New(s.url, "")
		if err := anon.Do(ctx, http.MethodPost, "/api/collections/"+notes+"/records", nil, map[string]any{"title": "x", "owner": alice.id}, nil); err == nil {
			t.Fatal("anonymous create passed the create rule")
		}
	})

	t.Run("files on shared storage are served by every replica", func(t *testing.T) {
		alice := signIn(t, s, "alice")
		path := filepath.Join(t.TempDir(), "hello.txt")
		want := "burrowDB file " + uniq("x")
		os.WriteFile(path, []byte(want), 0o644)
		raw, err := alice.c.UploadRecord(ctx, notes, "", map[string]string{"title": "with file", "owner": alice.id}, map[string]string{"att": path})
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		json.Unmarshal(raw, &rec)
		var tok struct {
			Token string `json:"token"`
		}
		su.Do(ctx, http.MethodPost, "/api/files/token", nil, nil, &tok)
		for _, c := range s.containers(t, "api") {
			st, body, err := replicaFile(c, fmt.Sprintf("/api/files/%s/%s/%s", notes, rec["id"], rec["att"]))
			if err != nil || st != 200 || string(body) != want {
				t.Fatalf("%s served the file as %d %q (%v)", c, st, body, err)
			}
		}
	})

	t.Run("collection changes reach every replica at once", func(t *testing.T) {
		name := uniq("e2e_prop")
		if err := su.Do(ctx, http.MethodPost, "/api/collections", nil, map[string]any{
			"name": name, "type": "base", "fields": []map[string]any{{"name": "a", "type": "text"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		for _, c := range s.containers(t, "api") {
			if st, body, err := replicaRequest(c, "GET", "/api/collections/"+name+"/records", su.Token, nil); err != nil || st != 200 {
				t.Fatalf("%s does not know the new collection yet: %d %s %v", c, st, body, err)
			}
		}
		// warm a few connections on every replica, add a field, then write it through every replica at once
		for i := 0; i < 3; i++ {
			for _, c := range s.containers(t, "api") {
				replicaRequest(c, "GET", "/api/collections/"+name+"/records", su.Token, nil)
			}
		}
		if err := su.Do(ctx, http.MethodPatch, "/api/collections/"+name, nil, map[string]any{
			"fields": []map[string]any{{"name": "a", "type": "text"}, {"name": "b", "type": "number"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		for i, c := range s.containers(t, "api") {
			st, body, err := replicaRequest(c, "POST", "/api/collections/"+name+"/records", su.Token, map[string]any{"a": "x", "b": i + 1})
			if err != nil || st != 200 {
				t.Fatalf("%s write after the schema change: %d %s %v", c, st, body, err)
			}
			if !strings.Contains(string(body), fmt.Sprintf(`"b":%d`, i+1)) {
				t.Fatalf("%s dropped the new field: %s", c, body)
			}
		}
	})

	t.Run("realtime events cross replicas", func(t *testing.T) {
		const subscribers = 6
		var got [subscribers]atomic.Int32
		var connected sync.WaitGroup
		connected.Add(subscribers)
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		for i := 0; i < subscribers; i++ {
			i := i
			var once sync.Once
			go su.Subscribe(sctx, []string{notes + "/*"}, func() { once.Do(connected.Done) }, func(ev client.Event) { got[i].Add(1) })
		}
		connected.Wait()
		holders := 0
		for _, c := range s.containers(t, "api") {
			out, _ := docker("exec", c, "wget", "-q", "-O", "-", "http://127.0.0.1:8090/metrics")
			for _, l := range strings.Split(out, "\n") {
				var n int
				if _, err := fmt.Sscanf(l, "burrow_realtime_clients %d", &n); err == nil && n > 0 {
					holders++
				}
			}
		}
		if holders < 2 {
			t.Logf("warning: subscribers landed on %d replica(s); cross-replica delivery is only partly exercised", holders)
		}
		alice := signIn(t, s, "alice")
		const writes = 8
		for i := 0; i < writes; i++ {
			if err := alice.c.Do(ctx, http.MethodPost, "/api/collections/"+notes+"/records", nil, map[string]any{"title": fmt.Sprint("rt ", i), "owner": alice.id}, nil); err != nil {
				t.Fatal(err)
			}
		}
		waitFor(t, 10*time.Second, "every subscriber gets every event", func() error {
			for i := range got {
				if n := got[i].Load(); n < writes {
					return fmt.Errorf("subscriber %d has %d of %d", i, n, writes)
				}
			}
			return nil
		})
		t.Logf("%d subscribers on %d replicas each got %d events", subscribers, holders, writes)
	})

	t.Run("a cron job runs once per minute across workers", func(t *testing.T) {
		if testing.Short() {
			t.Skip("takes about three minutes")
		}
		logCol := uniq("e2e_cron_log")
		if err := su.Do(ctx, http.MethodPost, "/api/collections", nil, map[string]any{
			"name": logCol, "type": "base", "fields": []map[string]any{{"name": "minute", "type": "text"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		hook := fmt.Sprintf(`cronAdd("e2e_tick", "* * * * *", () => {
  const r = new Record($app.findCollectionByNameOrId(%q))
  r.set("minute", new Date().toISOString().slice(0, 16))
  $app.save(r)
})
`, logCol)
		hookPath := filepath.Join(s.dir, "pb_hooks", "e2e_cron.pb.js")
		if err := os.WriteFile(hookPath, []byte(hook), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(hookPath)
		// Three workers and the API replicas all load the hook; only one process may run each tick.
		s.compose(t, "up", "-d", "--wait", "--no-deps", "--force-recreate", "--scale", "worker=3", "--scale", fmt.Sprintf("api=%d", len(s.containers(t, "api"))), "worker", "api")
		defer s.compose(t, "up", "-d", "--wait", "--no-deps", "--force-recreate", "--scale", "worker=1", "--scale", fmt.Sprintf("api=%d", len(s.containers(t, "api"))), "worker", "api")
		s.waitReady(t, time.Minute)
		su = s.superuser(t)

		counts := map[string]int{}
		waitFor(t, 4*time.Minute, "three full minutes of ticks", func() error {
			var items []map[string]any
			var page struct {
				Items []map[string]any `json:"items"`
			}
			if err := su.Do(ctx, http.MethodGet, "/api/collections/"+logCol+"/records", url.Values{"perPage": {"500"}}, nil, &page); err != nil {
				return err
			}
			items = page.Items
			counts = map[string]int{}
			for _, it := range items {
				counts[it["minute"].(string)]++
			}
			if len(counts) < 3 {
				return fmt.Errorf("%d minutes so far: %v", len(counts), counts)
			}
			return nil
		})
		for m, n := range counts {
			if n != 1 {
				t.Fatalf("minute %s ran %d times across the cluster: %v", m, n, counts)
			}
		}
		t.Logf("ticks per minute: %v", counts)
	})

	t.Run("killing an API replica loses no request", func(t *testing.T) {
		api := s.containers(t, "api")
		if len(api) < 2 {
			t.Skip("needs two API replicas")
		}
		victim := api[len(api)-1]
		codes := load(s.url+"/api/collections/"+notes+"/records", su.Token, 8*time.Second, 8, func() {
			time.Sleep(2 * time.Second)
			docker("kill", "--signal", "SIGKILL", victim)
		})
		defer func() {
			docker("start", victim)
			waitFor(t, time.Minute, victim+" healthy again", func() error {
				out, _ := docker("inspect", "-f", "{{.State.Health.Status}}", victim)
				if strings.TrimSpace(out) != "healthy" {
					return fmt.Errorf("%s", strings.TrimSpace(out))
				}
				return nil
			})
		}()
		t.Logf("status counts while killing %s: %v", victim, codes)
		for code, n := range codes {
			if code != 200 {
				t.Errorf("%d requests answered %d", n, code)
			}
		}
	})

	t.Run("a graceful replica stop drains without errors", func(t *testing.T) {
		api := s.containers(t, "api")
		if len(api) < 2 {
			t.Skip("needs two API replicas")
		}
		victim := api[0]
		codes := load(s.url+"/api/collections/"+notes+"/records", su.Token, 8*time.Second, 8, func() {
			time.Sleep(2 * time.Second)
			docker("stop", "-t", "20", victim)
		})
		docker("start", victim)
		t.Logf("status counts while stopping %s: %v", victim, codes)
		for code, n := range codes {
			if code != 200 {
				t.Errorf("%d requests answered %d", n, code)
			}
		}
		s.waitReady(t, time.Minute)
	})

	for _, svc := range []string{"pgbouncer", "postgres"} {
		svc := svc
		t.Run(svc+" restart answers 503 and recovers", func(t *testing.T) {
			codes := load(s.url+"/api/collections/"+notes+"/records", su.Token, 25*time.Second, 4, func() {
				time.Sleep(2 * time.Second)
				s.compose(t, "restart", svc)
			})
			t.Logf("status counts while restarting %s: %v", svc, codes)
			for code, n := range codes {
				if code != 200 && code != 503 && code != 502 {
					t.Errorf("%d requests answered %d (want 200, or 503 while the database is away)", n, code)
				}
			}
			waitFor(t, time.Minute, "all replicas serve again", func() error {
				for _, c := range s.containers(t, "api") {
					if st, body, err := replicaRequest(c, "GET", "/api/collections/"+notes+"/records", su.Token, nil); err != nil || st != 200 {
						return fmt.Errorf("%s: %d %s %v", c, st, body, err)
					}
				}
				return nil
			})
		})
	}

	t.Run("backup and restore across the cluster", func(t *testing.T) {
		alice := signIn(t, s, "alice")
		var keep map[string]any
		if err := alice.c.Do(ctx, http.MethodPost, "/api/collections/"+notes+"/records", nil, map[string]any{"title": "keep me", "owner": alice.id}, &keep); err != nil {
			t.Fatal(err)
		}
		name := uniq("e2e") + ".zip"
		su.HTTP.Timeout = 10 * time.Minute
		if err := su.Do(ctx, http.MethodPost, "/api/backups", nil, map[string]any{"name": name}, nil); err != nil {
			t.Fatalf("create backup: %v", err)
		}
		if err := alice.c.Do(ctx, http.MethodDelete, "/api/collections/"+notes+"/records/"+keep["id"].(string), nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		after := uniq("e2e_after_backup")
		if err := su.Do(ctx, http.MethodPost, "/api/collections", nil, map[string]any{"name": after, "type": "base"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := su.Do(ctx, http.MethodPost, "/api/backups/"+name+"/restore", nil, nil, nil); err != nil {
			t.Fatalf("restore: %v", err)
		}
		waitFor(t, 2*time.Minute, "every replica serves the restored data", func() error {
			tok := s.superuser(t).Token
			for _, c := range s.containers(t, "api") {
				st, body, err := replicaRequest(c, "GET", "/api/collections/"+notes+"/records/"+keep["id"].(string), tok, nil)
				if err != nil || st != 200 {
					return fmt.Errorf("%s: deleted record not back: %d %s %v", c, st, body, err)
				}
				if st, _, _ := replicaRequest(c, "GET", "/api/collections/"+after, tok, nil); st != 404 {
					return fmt.Errorf("%s still knows %s (status %d)", c, after, st)
				}
			}
			return nil
		})
	})
}

type user struct {
	c  *client.Client
	id string
}

func password(name string) string { return name + "-Passw0rd-e2e" }

func signUp(t *testing.T, s *stack, name string) user {
	t.Helper()
	anon := client.New(s.url, "")
	email := name + "@e2e.burrow.local"
	err := anon.Do(context.Background(), http.MethodPost, "/api/collections/users/records", nil, map[string]any{
		"email": email, "password": password(name), "passwordConfirm": password(name),
	}, nil)
	if err != nil && !strings.Contains(err.Error(), "validation_not_unique") {
		t.Fatalf("sign up %s: %v", name, err)
	}
	return signIn(t, s, name)
}

func signIn(t *testing.T, s *stack, name string) user {
	t.Helper()
	c := client.New(s.url, "")
	rec, err := c.AuthWithPassword(context.Background(), "users", name+"@e2e.burrow.local", password(name))
	if err != nil {
		t.Fatalf("sign in %s: %v", name, err)
	}
	return user{c: c, id: rec["id"].(string)}
}

// replicaFile downloads a file from one replica with busybox wget.
func replicaFile(container, path string) (int, []byte, error) {
	out, err := docker("exec", container, "wget", "-q", "-O", "-", "http://127.0.0.1:8090"+path)
	if err != nil {
		return 404, []byte(out), nil
	}
	return 200, []byte(out), nil
}

// load sends GETs from n goroutines for d, runs during() alongside, and counts the answers by status.
func load(target, token string, d time.Duration, n int, during func()) map[int]int {
	hc := &http.Client{Timeout: 10 * time.Second}
	var mu sync.Mutex
	codes := map[int]int{}
	stop := time.Now().Add(d)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				st := status(hc, http.MethodGet, target, token)
				mu.Lock()
				codes[st]++
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	during()
	wg.Wait()
	return codes
}
