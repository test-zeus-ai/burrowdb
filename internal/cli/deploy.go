package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	burrowdb "github.com/test-zeus-ai/burrowdb"
	"github.com/test-zeus-ai/burrowdb/internal/client"
)

type upFlags struct {
	dir         string
	source      string
	image       string
	replicas    int
	kubeContext string
	namespace   string
	release     string
	values      []string
	apply       bool
	yes         bool
	volumes     bool
	deleteKind  bool
	port        int
}

const defaultImage = "ghcr.io/test-zeus-ai/burrowdb:latest"

func newUpCmd() *cobra.Command {
	var f upFlags
	cmd := &cobra.Command{
		Use:   "up TARGET",
		Short: "Bring up a full burrowDB stack: local | kind | k8s | aws | gcp | azure",
		Long: `One command per target. Each brings up PostgreSQL, a connection pooler, S3-compatible file storage
(MinIO locally), the one-shot migrate step, API replicas and a cron worker.

  local   docker compose on this machine (http://127.0.0.1:8090)
  kind    a local Kubernetes cluster "burrowdb" with the Helm chart and in-cluster PostgreSQL and MinIO
  k8s     the Helm chart on an existing cluster (--kube-context is required, never the current context)
  aws     Terraform: VPC, EKS, RDS PostgreSQL, S3, then the Helm chart (plan only unless --apply --yes)
  gcp     Terraform: VPC, GKE, Cloud SQL, GCS (S3 interoperability), then the Helm chart (plan unless --apply --yes)
  azure   Terraform: VNet, AKS, Flexible Server, in-cluster MinIO for files (Blob has no S3 API) (plan unless --apply --yes)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch args[0] {
			case "local":
				return upLocal(&f)
			case "kind":
				return upKind(&f)
			case "k8s", "kubernetes":
				return upK8s(&f)
			case "aws", "gcp", "azure":
				return upCloud(args[0], &f)
			}
			return usageError{"unknown target " + args[0] + ": local, kind, k8s, aws, gcp or azure"}
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.dir, "dir", "", "where the stack files are written (default ~/.burrow/stacks/TARGET)")
	fl.StringVar(&f.source, "source", "", "build the image from this source checkout instead of pulling "+defaultImage)
	fl.StringVar(&f.image, "image", "", "image to run (default "+defaultImage+", or the --source build)")
	fl.IntVar(&f.replicas, "replicas", 2, "API replicas")
	fl.IntVar(&f.port, "port", 8090, "local: port on 127.0.0.1")
	fl.StringVar(&f.kubeContext, "kube-context", "", "k8s: kubectl context to install into (required)")
	fl.StringVar(&f.namespace, "namespace", "burrowdb", "k8s/kind: namespace")
	fl.StringVar(&f.release, "release", "burrowdb", "k8s/kind: Helm release name")
	fl.StringArrayVar(&f.values, "values", nil, "k8s/kind: extra Helm values file (repeatable)")
	fl.BoolVar(&f.apply, "apply", false, "aws/gcp/azure: apply the plan (needs --yes)")
	fl.BoolVar(&f.yes, "yes", false, "confirm an apply that creates billable cloud resources")
	return cmd
}

func newDownCmd() *cobra.Command {
	var f upFlags
	cmd := &cobra.Command{
		Use:   "down TARGET",
		Short: "Stop a stack brought up with `burrow up` (data is kept unless asked)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := stackDir(args[0], f.dir)
			if err != nil {
				return err
			}
			switch args[0] {
			case "local":
				a := []string{"compose", "-p", "burrowdb", "down"}
				if f.volumes {
					if !f.yes {
						return usageError{"--volumes deletes the database and files: pass --yes"}
					}
					a = append(a, "--volumes")
				}
				return run(dir, "docker", a...)
			case "kind":
				if f.deleteKind {
					return run("", "kind", "delete", "cluster", "--name", "burrowdb")
				}
				return run("", "helm", "--kube-context", "kind-burrowdb", "uninstall", f.release, "-n", f.namespace)
			case "k8s", "kubernetes":
				if f.kubeContext == "" {
					return usageError{"--kube-context is required"}
				}
				return run("", "helm", "--kube-context", f.kubeContext, "uninstall", f.release, "-n", f.namespace)
			case "aws", "gcp", "azure":
				if !f.yes {
					return usageError{"terraform destroy deletes the cloud database and storage: pass --yes"}
				}
				return run(dir, "terraform", "destroy", "-auto-approve")
			}
			return usageError{"unknown target " + args[0]}
		},
	}
	cmd.Flags().StringVar(&f.dir, "dir", "", "stack directory (default ~/.burrow/stacks/TARGET)")
	cmd.Flags().BoolVar(&f.volumes, "volumes", false, "local: also delete the database and file volumes")
	cmd.Flags().BoolVar(&f.deleteKind, "delete-cluster", false, "kind: delete the whole kind cluster")
	cmd.Flags().StringVar(&f.kubeContext, "kube-context", "", "k8s: kubectl context")
	cmd.Flags().StringVar(&f.namespace, "namespace", "burrowdb", "namespace")
	cmd.Flags().StringVar(&f.release, "release", "burrowdb", "Helm release name")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm")
	return cmd
}

func stackDir(target, dir string) (string, error) {
	if dir != "" {
		return filepath.Abs(dir)
	}
	return filepath.Join(client.ConfigDir(), "stacks", target), nil
}

func run(dir, name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Stdout = os.Stderr // keep stdout for the JSON result
	c.Stderr = os.Stderr
	c.Env = os.Environ()
	fmt.Fprintf(os.Stderr, "+ %s %s\n", name, strings.Join(args, " "))
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func need(bins ...string) error {
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			return fmt.Errorf("%s is not installed (needed for this target)", b)
		}
	}
	return nil
}

func secret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ensureEnv writes defaults into an env file, keeping values already there (secrets survive re-runs).
func ensureEnv(path string, defaults [][2]string) (map[string]string, error) {
	have := map[string]string{}
	var order []string
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), "="); ok && !strings.HasPrefix(strings.TrimSpace(k), "#") {
				have[k] = v
				order = append(order, k)
			}
		}
		f.Close()
	}
	for _, kv := range defaults {
		if _, ok := have[kv[0]]; !ok {
			have[kv[0]] = kv[1]
			order = append(order, kv[0])
		}
	}
	var b strings.Builder
	b.WriteString("# burrowDB stack settings. Secrets were generated on first `burrow up`; keep this file private.\n")
	for _, k := range order {
		fmt.Fprintf(&b, "%s=%s\n", k, have[k])
	}
	return have, os.WriteFile(path, []byte(b.String()), 0o600)
}

func buildImage(f *upFlags) (string, error) {
	if f.image != "" {
		return f.image, nil
	}
	if f.source == "" {
		return defaultImage, nil
	}
	src, err := filepath.Abs(f.source)
	if err != nil {
		return "", err
	}
	if err := run(src, "docker", "build", "-t", "burrowdb:local", "."); err != nil {
		return "", err
	}
	return "burrowdb:local", nil
}

func upLocal(f *upFlags) error {
	if err := need("docker"); err != nil {
		return err
	}
	dir, err := stackDir("local", f.dir)
	if err != nil {
		return err
	}
	if err := copyEmbedded(burrowdb.Deploy, "deploy/compose", dir); err != nil {
		return err
	}
	image, err := buildImage(f)
	if err != nil {
		return err
	}
	env, err := ensureEnv(filepath.Join(dir, ".env"), [][2]string{
		{"BURROW_IMAGE", image},
		{"BURROW_PORT", fmt.Sprint(f.port)},
		{"BURROW_API_REPLICAS", fmt.Sprint(f.replicas)},
		{"POSTGRES_PASSWORD", secret(16)},
		{"BURROW_ENCRYPTION_KEY", secret(16)},
		{"MINIO_ROOT_USER", "burrow"},
		{"MINIO_ROOT_PASSWORD", secret(16)},
		{"BURROW_SUPERUSER_EMAIL", "admin@burrow.local"},
		{"BURROW_SUPERUSER_PASSWORD", base64.RawURLEncoding.EncodeToString([]byte(secret(9)))},
	})
	if err != nil {
		return err
	}
	// The image and replica count follow the flags when given explicitly.
	if f.image != "" || f.source != "" {
		env["BURROW_IMAGE"] = image
	}
	os.Setenv("BURROW_IMAGE", env["BURROW_IMAGE"])
	// --renew-anon-volumes: /data in the burrow containers is scratch space; a recreated container must not
	// inherit an old one (with another owner) from a previous image.
	// The default pull policy fetches only missing images, so a local --source build is used as is.
	if err := run(dir, "docker", "compose", "-p", "burrowdb", "up", "-d", "--wait", "--renew-anon-volumes", "--scale", "api="+fmt.Sprint(f.replicas)); err != nil {
		return err
	}
	base := "http://127.0.0.1:" + env["BURROW_PORT"]
	if err := waitReady(base, 3*time.Minute); err != nil {
		return err
	}
	return emit(map[string]any{
		"url":       base,
		"dashboard": base + "/_/",
		"replicas":  f.replicas,
		"stackDir":  dir,
		"superuser": env["BURROW_SUPERUSER_EMAIL"],
		"password":  "in " + filepath.Join(dir, ".env") + " (BURROW_SUPERUSER_PASSWORD)",
		"next":      "BURROW_PASSWORD=... burrow login --url " + base + " --email " + env["BURROW_SUPERUSER_EMAIL"],
	})
}

func waitReady(base string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	hc := &http.Client{Timeout: 3 * time.Second}
	for {
		resp, err := hc.Get(base + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become ready within %s (see `docker compose -p burrowdb logs`)", base, timeout)
		}
		time.Sleep(2 * time.Second)
	}
}

func helmInstall(f *upFlags, kubeContext, chartDir string, extra ...string) error {
	a := []string{"--kube-context", kubeContext, "upgrade", "--install", f.release, chartDir,
		"-n", f.namespace, "--create-namespace", "--wait", "--timeout", "10m",
		"--set", fmt.Sprintf("api.replicas=%d", f.replicas)}
	for _, v := range f.values {
		a = append(a, "-f", v)
	}
	return run("", "helm", append(a, extra...)...)
}

func imageSet(image string) []string {
	repo, tag := image, "latest"
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		repo, tag = image[:i], image[i+1:]
	}
	return []string{"--set", "image.repository=" + repo, "--set", "image.tag=" + tag}
}

func upKind(f *upFlags) error {
	if err := need("kind", "helm", "kubectl", "docker"); err != nil {
		return err
	}
	dir, err := stackDir("kind", f.dir)
	if err != nil {
		return err
	}
	if err := copyEmbedded(burrowdb.Deploy, "charts/burrowdb", filepath.Join(dir, "chart")); err != nil {
		return err
	}
	out, _ := exec.Command("kind", "get", "clusters").Output()
	if !strings.Contains("\n"+string(out), "\nburrowdb\n") {
		if err := run("", "kind", "create", "cluster", "--name", "burrowdb", "--wait", "120s"); err != nil {
			return err
		}
	}
	image, err := buildImage(f)
	if err != nil {
		return err
	}
	extra := append(imageSet(image), "-f", filepath.Join(dir, "chart", "values-local.yaml"))
	if image == "burrowdb:local" {
		if err := run("", "kind", "load", "docker-image", image, "--name", "burrowdb"); err != nil {
			return err
		}
		extra = append(extra, "--set", "image.pullPolicy=Never")
	}
	if err := helmInstall(f, "kind-burrowdb", filepath.Join(dir, "chart"), extra...); err != nil {
		return err
	}
	return emit(map[string]any{
		"context":   "kind-burrowdb",
		"namespace": f.namespace,
		"next":      fmt.Sprintf("kubectl --context kind-burrowdb -n %s port-forward svc/%s 8090:80", f.namespace, f.release),
		"superuser": fmt.Sprintf("kubectl --context kind-burrowdb -n %s get secret %s -o jsonpath='{.data.superuser-password}' | base64 -d", f.namespace, chartFullname(f.release)),
	})
}

func upK8s(f *upFlags) error {
	if f.kubeContext == "" {
		return usageError{"--kube-context is required: burrow never installs into the current context by default"}
	}
	if err := need("helm"); err != nil {
		return err
	}
	dir, err := stackDir("k8s", f.dir)
	if err != nil {
		return err
	}
	if err := copyEmbedded(burrowdb.Deploy, "charts/burrowdb", filepath.Join(dir, "chart")); err != nil {
		return err
	}
	image, err := buildImage(f)
	if err != nil {
		return err
	}
	if len(f.values) == 0 {
		return usageError{"pass --values with at least postgres.host and postgres.password (or postgres.existingSecret) and s3 settings; see charts/burrowdb/values.yaml"}
	}
	if err := helmInstall(f, f.kubeContext, filepath.Join(dir, "chart"), imageSet(image)...); err != nil {
		return err
	}
	return emit(map[string]any{"context": f.kubeContext, "namespace": f.namespace, "release": f.release})
}

func upCloud(target string, f *upFlags) error {
	if err := need("terraform"); err != nil {
		return err
	}
	dir, err := stackDir(target, f.dir)
	if err != nil {
		return err
	}
	if err := copyEmbedded(burrowdb.Deploy, "deploy/terraform/"+target, dir); err != nil {
		return err
	}
	if err := copyEmbedded(burrowdb.Deploy, "charts/burrowdb", filepath.Join(dir, "chart")); err != nil {
		return err
	}
	if err := run(dir, "terraform", "init", "-input=false"); err != nil {
		return err
	}
	if !f.apply {
		if err := run(dir, "terraform", "plan", "-input=false", "-out=burrow.tfplan"); err != nil {
			return err
		}
		return emit(map[string]any{"planned": true, "dir": dir,
			"next": "review the plan, then: burrow up " + target + " --apply --yes"})
	}
	if !f.yes {
		return usageError{"--apply creates billable resources in your " + target + " account: pass --yes"}
	}
	if err := run(dir, "terraform", "apply", "-input=false", "-auto-approve"); err != nil {
		return err
	}
	out, _ := exec.Command("terraform", "-chdir="+dir, "output", "-json").Output()
	return emit(map[string]any{"applied": true, "dir": dir, "outputs": string(out)})
}

// chartFullname mirrors the chart's burrowdb.fullname: the release name when it already contains "burrowdb".
func chartFullname(release string) string {
	if strings.Contains(release, "burrowdb") {
		return release
	}
	return release + "-burrowdb"
}
