package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveTokenTightensAnExistingFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BURROW_HOME", dir)
	path := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveToken("http://h", "tok"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	if u, tok := Resolve("", ""); u != "http://h" || tok != "tok" {
		t.Fatalf("got %s %s", u, tok)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".credentials-*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestCheckPath(t *testing.T) {
	for p, ok := range map[string]bool{
		"/api/collections/posts/records":       true,
		"/api/collections/../records":          false,
		"/api/collections/./records":           false,
		"/api/collections/%2e%2e/records":      false,
		"/api/collections/a%2Fb/records":       false,
		"/api/collections/posts/records/abc12": true,
	} {
		if err := CheckPath(p); (err == nil) != ok {
			t.Errorf("%s: err=%v, want ok=%v", p, err, ok)
		}
	}
}

func TestDoRefusesDotSegmentsWithoutARequest(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	err := New(srv.URL, "").Do(context.Background(), http.MethodGet, "/api/collections/../records", nil, nil, nil)
	var pe *PathError
	if !errors.As(err, &pe) || hit {
		t.Fatalf("err=%v hit=%v", err, hit)
	}
}

func TestSubscribeReportsAServerClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event:PB_CONNECT\ndata:{\"clientId\":\"c1\"}\n\n"))
	}))
	defer srv.Close()
	connected := false
	err := New(srv.URL, "").Subscribe(context.Background(), []string{"posts/*"}, func() { connected = true }, func(Event) {})
	if !connected || !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("connected=%v err=%v", connected, err)
	}
}
