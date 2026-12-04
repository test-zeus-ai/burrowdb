//go:build e2e

// Package e2e runs burrowDB end to end against a stack brought up by `burrow up local`.
//
//	burrow up local --source . --replicas 3
//	E2E_STACK_DIR=~/.burrow/stacks/local go test -tags e2e -v -timeout 30m ./test/e2e
//
// The tests read the superuser and secrets from the stack's .env, reach the API through the edge, and reach
// single replicas, PostgreSQL and pgbouncer with docker exec / docker compose. They kill and restart
// containers: never point them at a stack you care about.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/test-zeus-ai/burrowdb/internal/client"
)

type stack struct {
	dir     string
	url     string
	env     map[string]string
	project string
}

func loadStack(t *testing.T) *stack {
	t.Helper()
	dir := os.Getenv("E2E_STACK_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".burrow", "stacks", "local")
	}
	f, err := os.Open(filepath.Join(dir, ".env"))
	if err != nil {
		t.Skipf("no stack at %s (run `burrow up local`): %v", dir, err)
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok && !strings.HasPrefix(k, "#") {
			env[k] = v
		}
	}
	port := env["BURROW_PORT"]
	if port == "" {
		port = "8090"
	}
	return &stack{dir: dir, url: "http://127.0.0.1:" + port, env: env, project: "burrowdb"}
}

func (s *stack) superuser(t *testing.T) *client.Client {
	t.Helper()
	c := client.New(s.url, "")
	if _, err := c.AuthWithPassword(context.Background(), "_superusers", s.env["BURROW_SUPERUSER_EMAIL"], s.env["BURROW_SUPERUSER_PASSWORD"]); err != nil {
		t.Fatalf("superuser login: %v", err)
	}
	return c
}

func (s *stack) compose(t *testing.T, args ...string) string {
	t.Helper()
	out, err := s.composeErr(args...)
	if err != nil {
		t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (s *stack) composeErr(args ...string) (string, error) {
	c := exec.Command("docker", append([]string{"compose", "-p", s.project}, args...)...)
	c.Dir = s.dir
	c.Env = os.Environ()
	out, err := c.CombinedOutput()
	return string(out), err
}

func docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	return string(out), err
}

// containers returns the running container names of a service, sorted.
func (s *stack) containers(t *testing.T, service string) []string {
	t.Helper()
	out, err := docker("ps", "--filter", "label=com.docker.compose.project="+s.project,
		"--filter", "label=com.docker.compose.service="+service, "--format", "{{.Names}}")
	if err != nil {
		t.Fatal(err)
	}
	names := strings.Fields(out)
	sort.Strings(names)
	return names
}

// replicaRequest sends a request to one API replica from inside its container (replicas publish no port), with
// the burrow CLI that the image carries. It returns the HTTP status and body.
func replicaRequest(container, method, path, token string, body any) (int, json.RawMessage, error) {
	args := []string{"exec", "-i", container, "burrow", "--url", "http://127.0.0.1:8090", "--token", token, "api", "-i", method, path}
	if body != nil {
		args = append(args, "-")
	}
	cmd := exec.Command("docker", args...)
	if body != nil {
		b, _ := json.Marshal(body)
		cmd.Stdin = bytes.NewReader(b)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, nil, fmt.Errorf("%v: %s", err, out)
	}
	var r struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return 0, nil, fmt.Errorf("unexpected output %q: %w", out, err)
	}
	return r.Status, r.Body, nil
}

// waitFor polls fn until it returns nil or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var err error
	for time.Now().Before(deadline) {
		if err = fn(); err == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("%s: not within %s: %v", what, timeout, err)
}

func (s *stack) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	hc := &http.Client{Timeout: 3 * time.Second}
	waitFor(t, timeout, "stack ready", func() error {
		resp, err := hc.Get(s.url + "/readyz")
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("readyz %d", resp.StatusCode)
		}
		return nil
	})
}

func uniq(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano()%1_000_000_000)
}

// status sends one request through the edge and returns its HTTP status (0 when the connection failed).
func status(hc *http.Client, method, url, token string) int {
	req, _ := http.NewRequest(method, url, nil)
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}
