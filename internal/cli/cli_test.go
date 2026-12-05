package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/test-zeus-ai/burrowdb/internal/client"
)

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("BURROW_HOME", t.TempDir())
	t.Setenv("BURROW_URL", "")
	t.Setenv("BURROW_TOKEN", "")
	gf = globalFlags{}
}

func TestExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&client.APIError{Status: 401}, ExitAuth},
		{&client.APIError{Status: 404}, ExitNotFound},
		{&client.APIError{Status: 412}, ExitConflict},
		{&client.APIError{Status: 400}, ExitBadInput},
		{&client.APIError{Status: 429}, ExitUnavailable},
		{&client.APIError{Status: 503}, ExitUnavailable},
		{usageError{"x"}, ExitUsage},
		{&client.PathError{Path: "/a/.."}, ExitUsage},
		{exitError{ExitUnavailable, "not ready"}, ExitUnavailable},
		{fmt.Errorf("dial: connection refused"), ExitUnavailable},
		{errors.New("other"), ExitError},
	} {
		if got := ExitCode(tc.err); got != tc.want {
			t.Errorf("%v: got %d want %d", tc.err, got, tc.want)
		}
	}
}

func TestCobraCommandLineErrorsExit2(t *testing.T) {
	isolate(t)
	for _, args := range [][]string{
		{"no-such-command"},
		{"status", "--no-such-flag"},
		{"records", "get", "only-one-arg"},
		{"records", "list", "posts", "--per-page", "abc"},
		{"migrate-from-pocketbase", "copy", "-no-such-flag"},
	} {
		err := Execute(args)
		if err == nil || ExitCode(err) != ExitUsage {
			t.Errorf("%v: err=%v code=%d, want %d", args, err, ExitCode(err), ExitUsage)
		}
	}
}

func TestRecordsAllRejectsPerPageZero(t *testing.T) {
	isolate(t)
	err := Execute([]string{"--url", "http://127.0.0.1:1", "records", "list", "posts", "--all", "--per-page", "0"})
	if ExitCode(err) != ExitUsage {
		t.Fatalf("got %v", err)
	}
}

func TestDoctorExitsNonZeroWhenNotReady(t *testing.T) {
	isolate(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"code":200}`))
		case "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"database unavailable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	err := Execute([]string{"--url", srv.URL, "-o", "json", "doctor"})
	if ExitCode(err) != ExitUnavailable {
		t.Fatalf("not ready: got %v (code %d)", err, ExitCode(err))
	}
}

func TestSplitImage(t *testing.T) {
	for in, want := range map[string][2]string{
		"ghcr.io/o/burrowdb:1.2":                   {"ghcr.io/o/burrowdb", "1.2"},
		"burrowdb":                                 {"burrowdb", "latest"},
		"registry.local:5000/x":                    {"registry.local:5000/x", "latest"},
		"registry.local:5000/x:1.0":                {"registry.local:5000/x", "1.0"},
		"ghcr.io/o/b@sha256:abc":                   {"ghcr.io/o/b", "latest@sha256:abc"},
		"registry.local:5000/x:1.0@sha256:deadbee": {"registry.local:5000/x", "1.0@sha256:deadbee"},
	} {
		r, tag := splitImage(in)
		if r != want[0] || tag != want[1] {
			t.Errorf("%s: got %s %s", in, r, tag)
		}
	}
}

func TestStackDirs(t *testing.T) {
	isolate(t)
	a, _ := stackDirFor("aws", "", "default")
	b, _ := stackDirFor("aws", "", "staging")
	if a == b || !strings.HasSuffix(a, filepath.Join("stacks", "aws")) || !strings.HasSuffix(b, filepath.Join("stacks", "aws-staging")) {
		t.Fatalf("got %s and %s", a, b)
	}
	if _, err := stackDirFor("aws", "", "../x"); err == nil {
		t.Fatal("a stack name with a path must be refused")
	}
	v := cloudVars(&upFlags{image: "r/x:1", replicas: 5, replicasSet: true, stack: "staging"})
	if v["image"] != "r/x:1" || v["api_replicas"] != 5 || v["name"] != "burrowdb-staging" {
		t.Fatalf("vars %v", v)
	}
	if v := cloudVars(&upFlags{replicas: 2, stack: "default"}); len(v) != 0 {
		t.Fatalf("defaults must leave the module defaults alone: %v", v)
	}
}

func TestInstallModuleKeepsEditedFiles(t *testing.T) {
	dir := t.TempDir()
	if changed, err := installModule("aws", dir, false); err != nil || len(changed) != 0 {
		t.Fatalf("first install: %v %v", changed, err)
	}
	main := filepath.Join(dir, "main.tf")
	if err := os.WriteFile(main, []byte("# edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := installModule("aws", dir, false)
	if err != nil || len(changed) != 1 || changed[0] != main {
		t.Fatalf("second install: %v %v", changed, err)
	}
	if b, _ := os.ReadFile(main); string(b) != "# edited\n" {
		t.Fatal("main.tf was overwritten")
	}
	if _, err := os.Stat(main + ".new"); err != nil {
		t.Fatal("main.tf.new was not written")
	}
	if _, err := installModule("aws", dir, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(main); string(b) == "# edited\n" {
		t.Fatal("--upgrade-module must replace main.tf")
	}
	fi, _ := os.Stat(main)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("main.tf mode %v", fi.Mode().Perm())
	}
}

func TestTightenStack(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"terraform.tfstate", "terraform.tfstate.backup", "burrow.tfplan"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(dir, 0o755)
	tightenStack(dir)
	for _, f := range []string{"terraform.tfstate", "terraform.tfstate.backup", "burrow.tfplan"} {
		fi, _ := os.Stat(filepath.Join(dir, f))
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", f, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("dir: %v", fi.Mode().Perm())
	}
}

func TestCloudApplyRefusesWithoutASavedPlan(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	err := upCloud("aws", &upFlags{dir: dir, apply: true, yes: true, stack: "default"})
	if err == nil {
		t.Fatal("apply without a plan must fail")
	}
	var ue usageError
	if !errors.As(err, &ue) && !strings.Contains(err.Error(), "terraform is not installed") {
		t.Fatalf("got %v", err)
	}
}

func TestWatchRealtimeReconnectsAndReportsBadData(t *testing.T) {
	var connects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			return
		}
		connects.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event:PB_CONNECT\ndata:{\"clientId\":\"c\"}\n\nevent:posts\ndata:{\"action\":\"create\"}\n\nevent:posts\ndata:not json\n\n"))
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := watchRealtime(ctx, client.New(srv.URL, ""), []string{"posts/*"}, false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if connects.Load() < 2 {
		t.Fatalf("expected a reconnect, got %d connects", connects.Load())
	}
	if !strings.Contains(out.String(), `"action":"create"`) || !strings.Contains(errOut.String(), "not JSON") {
		t.Fatalf("out=%q err=%q", out.String(), errOut.String())
	}
	out.Reset()
	if err := watchRealtime(context.Background(), client.New(srv.URL, ""), []string{"posts/*"}, true, &out, &errOut); !errors.Is(err, client.ErrStreamClosed) {
		t.Fatalf("--once: got %v", err)
	}
}

func TestImageForVersion(t *testing.T) {
	cases := map[string]string{
		"dev":        "ghcr.io/test-zeus-ai/burrowdb:latest",
		"":           "ghcr.io/test-zeus-ai/burrowdb:latest",
		"v0.1.0":     "ghcr.io/test-zeus-ai/burrowdb:0.1.0",
		"0.2.0-rc.1": "ghcr.io/test-zeus-ai/burrowdb:0.2.0-rc.1",
		"abc1234":    "ghcr.io/test-zeus-ai/burrowdb:latest",
	}
	for in, want := range cases {
		if got := imageForVersion(in); got != want {
			t.Errorf("imageForVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultBackupName(t *testing.T) {
	got := defaultBackupName(time.Date(2026, 12, 5, 4, 5, 0, 0, time.FixedZone("x", 3600)))
	if got != "pb_backup_20261205030500.zip" {
		t.Fatalf("defaultBackupName = %q", got)
	}
}

func TestRecordColumns(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "id,created,updated",
		"id, title,slug":    "id,title,slug",
		"*,expand.author.x": "id,created,updated",
	} {
		if got := strings.Join(recordColumns(in), ","); got != want {
			t.Errorf("recordColumns(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPresentColumnsDropsMissing(t *testing.T) {
	items := []map[string]any{{"id": "a", "title": "x"}, {"id": "b", "title": nil}}
	if got := strings.Join(presentColumns(items, []string{"id", "created", "title"}), ","); got != "id,title" {
		t.Fatalf("presentColumns = %q", got)
	}
	if got := len(presentColumns(nil, []string{"id", "created"})); got != 2 {
		t.Fatalf("no rows should keep every header, got %d", got)
	}
}
