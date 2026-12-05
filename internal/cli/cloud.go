package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	burrowdb "github.com/test-zeus-ai/burrowdb"
)

const planFile = "burrow.tfplan"

// stackDirFor is stackDir with a stack name for the cloud targets: each stack has its own
// directory, so a second account, region or environment never reuses the first one's state.
func stackDirFor(target, dir, stack string) (string, error) {
	if dir != "" || !isCloud(target) {
		return stackDir(target, dir)
	}
	if err := validStackName(stack); err != nil {
		return "", err
	}
	if stack == "" || stack == "default" {
		return stackDir(target, "")
	}
	return stackDir(target+"-"+stack, "")
}

func isCloud(target string) bool { return target == "aws" || target == "gcp" || target == "azure" }

var stackNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)

func validStackName(s string) error {
	if s == "" || s == "default" || stackNameRe.MatchString(s) {
		return nil
	}
	return usageError{"--stack must be lowercase letters, digits and dashes, starting with a letter, at most 20 characters"}
}

// cloudVars are the Terraform variables burrow sets from its flags. They are kept in
// burrow.auto.tfvars.json so plan, apply and destroy all see the same values.
func cloudVars(f *upFlags) map[string]any {
	v := map[string]any{}
	if f.image != "" {
		v["image"] = f.image
	}
	if f.replicasSet {
		v["api_replicas"] = f.replicas
	}
	if f.stack != "" && f.stack != "default" {
		v["name"] = "burrowdb-" + f.stack
	}
	return v
}

func writeCloudVars(dir string, vars map[string]any) error {
	path := filepath.Join(dir, "burrow.auto.tfvars.json")
	have := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &have); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
	}
	for k, val := range vars {
		have[k] = val
	}
	if len(have) == 0 {
		return nil
	}
	b, err := json.MarshalIndent(have, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), 0o600)
}

// installModule copies the embedded Terraform module and chart into dir. Files that already
// exist are kept (the operator may have edited them, and the state was planned against them);
// when the embedded copy differs it is written next to it as FILE.new and reported.
// With upgrade the embedded copies replace what is there.
func installModule(target, dir string, upgrade bool) ([]string, error) {
	var changed []string
	copyTree := func(root, dst string) error {
		return fs.WalkDir(burrowdb.Deploy, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
			out := filepath.Join(dst, filepath.FromSlash(rel))
			if d.IsDir() {
				return os.MkdirAll(out, 0o700)
			}
			b, err := fs.ReadFile(burrowdb.Deploy, p)
			if err != nil {
				return err
			}
			cur, err := os.ReadFile(out)
			switch {
			case errors.Is(err, fs.ErrNotExist) || upgrade:
				return writeFileAtomic(out, b, 0o600)
			case err != nil:
				return err
			case !bytes.Equal(cur, b):
				changed = append(changed, out)
				return writeFileAtomic(out+".new", b, 0o600)
			}
			return nil
		})
	}
	if err := copyTree("deploy/terraform/"+target, dir); err != nil {
		return nil, err
	}
	if err := copyTree("charts/burrowdb", filepath.Join(dir, "chart")); err != nil {
		return nil, err
	}
	return changed, nil
}

// tightenStack makes the stack directory and the files that hold secrets (Terraform state,
// plans, tfvars) readable by the owner only.
func tightenStack(dir string) {
	_ = os.Chmod(dir, 0o700)
	for _, pat := range []string{"terraform.tfstate*", "*.tfplan", "*.tfvars*", ".terraform"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pat))
		for _, m := range matches {
			fi, err := os.Lstat(m)
			if err != nil || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if fi.IsDir() {
				_ = os.Chmod(m, 0o700)
			} else {
				_ = os.Chmod(m, 0o600)
			}
		}
	}
}

// printCloudIdentity shows which account, project or subscription and region the ambient
// credentials point at, so nobody applies into the wrong one. Best effort.
func printCloudIdentity(target string) {
	say := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	try := func(name string, args ...string) string {
		if _, err := exec.LookPath(name); err != nil {
			return "(" + name + " is not installed: cannot show it; check your credentials before applying)"
		}
		out, err := exec.Command(name, args...).Output()
		if err != nil {
			return "(" + name + " " + strings.Join(args, " ") + " failed: " + err.Error() + ")"
		}
		return strings.TrimSpace(string(out))
	}
	switch target {
	case "aws":
		say("AWS identity: %s", try("aws", "sts", "get-caller-identity", "--query", "[Account,Arn]", "--output", "text"))
		say("AWS profile:  %s", envOr("AWS_PROFILE", "default"))
		say("Region:       %s", envOr("TF_VAR_region", "the module default (variable \"region\" in main.tf)"))
	case "gcp":
		say("gcloud account: %s", try("gcloud", "config", "get-value", "account"))
		say("Project:        %s", envOr("TF_VAR_project", "TF_VAR_project is not set (required)"))
		say("Region:         %s", envOr("TF_VAR_region", "the module default (variable \"region\" in main.tf)"))
	case "azure":
		say("Azure subscription: %s", try("az", "account", "show", "--query", "[name,id,user.name]", "--output", "tsv"))
		say("Location:           %s", envOr("TF_VAR_location", "the module default (variable \"location\" in main.tf)"))
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func upCloud(target string, f *upFlags) error {
	if f.source != "" {
		return usageError{"--source builds a local image the cloud cannot pull: push an image and pass --image"}
	}
	if err := need("terraform"); err != nil {
		return err
	}
	dir, err := stackDirFor(target, f.dir, f.stack)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	defer tightenStack(dir)
	tightenStack(dir)

	if f.apply {
		// Apply exactly the plan that was reviewed; never re-plan here.
		if !f.yes {
			return usageError{"--apply creates billable resources in your " + target + " account: pass --yes"}
		}
		if f.image != "" || f.replicasSet || f.upgrade {
			return usageError{"--apply applies the saved plan as it is: pass --image, --replicas and --upgrade-module to the plan step (burrow up " + target + stackArg(f) + ") instead"}
		}
		if _, err := os.Stat(filepath.Join(dir, planFile)); err != nil {
			return usageError{"no saved plan in " + dir + ": run `burrow up " + target + stackArg(f) + "` first and review it"}
		}
		printCloudIdentity(target)
		if err := run(dir, "terraform", "apply", "-input=false", planFile); err != nil {
			return err
		}
		_ = os.Remove(filepath.Join(dir, planFile)) // a plan applies once
		out, _ := exec.Command("terraform", "-chdir="+dir, "output", "-json").Output()
		return emit(map[string]any{"applied": true, "dir": dir, "outputs": json.RawMessage(nonEmptyJSON(out))})
	}

	changed, err := installModule(target, dir, f.upgrade)
	if err != nil {
		return err
	}
	if err := writeCloudVars(dir, cloudVars(f)); err != nil {
		return err
	}
	printCloudIdentity(target)
	fmt.Fprintln(os.Stderr, "Note: applying this plan creates billable resources (a Kubernetes cluster, a managed PostgreSQL, storage, a load balancer).")
	if len(changed) > 0 {
		fmt.Fprintf(os.Stderr, "Kept your existing module files; this binary ships newer copies next to them as .new: %s\n"+
			"Compare them, or pass --upgrade-module to replace them.\n", strings.Join(changed, ", "))
	}
	if err := run(dir, "terraform", "init", "-input=false"); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, planFile))
	if err := run(dir, "terraform", "plan", "-input=false", "-out="+planFile); err != nil {
		return err
	}
	return emit(map[string]any{"planned": true, "dir": dir, "plan": filepath.Join(dir, planFile),
		"next": "review the plan above, then: burrow up " + target + stackArg(f) + " --apply --yes"})
}

func stackArg(f *upFlags) string {
	if f.stack == "" || f.stack == "default" {
		return ""
	}
	return " --stack " + f.stack
}

func nonEmptyJSON(b []byte) []byte {
	if len(bytes.TrimSpace(b)) == 0 || !json.Valid(b) {
		return []byte("null")
	}
	return b
}

// writeFileAtomic writes to a temporary file in the same directory and renames it over path,
// so the file always has mode perm, even when it already existed with a wider one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
