package scriptstest

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/gittest"
	"github.com/katl-dev/katl/internal/workstationtest"
)

// This file owns how a CI checkout survives a stalled transfer.
// actions/checkout retries a failed git command but never times one out, and it
// runs before the repository exists, so no local action can wrap it. Every
// workflow that checks out sets Git's low-speed abort in its env instead. The
// abort covers waiting for an HTTP response and the transfer, not the TCP
// connect or the TLS handshake, which outlast the step's timeout. So every
// checkout is a pair of steps: the first may fail, and the second repeats it
// when it did. A job whose checkouts fail in a traced workflow uploads Git's
// curl trace to show which phase stalled.
const (
	lowSpeedLimit    = "1"
	lowSpeedSeconds  = 15
	checkoutTraceLog = "/tmp/katl-git-curl-trace.log"

	// actions/checkout makes three attempts with at most 20 seconds between
	// them. Each may spend a few seconds outside the stall window, and the step
	// needs some time of its own.
	checkoutSeconds = 3*(lowSpeedSeconds+7) + 2*20 + 10

	retrySuffix = "-retry"
	// checkedOut is the only condition under which a step that runs after a
	// failure may use the repository. The first attempt's outcome stays failure
	// when the second one succeeds.
	checkedOut = "(steps.checkout.outcome == 'success' || steps.checkout-retry.outcome == 'success')"
)

// checkoutRetried reports whether retry repeats the checkout first after it
// failed.
func checkoutRetried(first, retry workflowStep) bool {
	return first.ID != "" && first.ContinueOnError && !retry.ContinueOnError &&
		retry.ID == first.ID+retrySuffix &&
		retry.If == "steps."+first.ID+".outcome == 'failure'" &&
		retry.Uses == first.Uses && retry.Timeout == first.Timeout && maps.Equal(retry.With, first.With)
}

// tracedWorkflows run the checkouts of pull requests and merge groups.
var tracedWorkflows = []string{
	"ci.yml",
	"hosted-vmtests.yml",
	"kernel-qualification.yml",
	"production-build.yml",
	"production-vmtests.yml",
}

// repositoryFile matches a run script that executes a file of the checkout.
var repositoryFile = regexp.MustCompile(`(^|[\s"'])(\./)?(\.github|scripts)/`)

func isCheckout(uses string) bool {
	return strings.HasPrefix(strings.ToLower(uses), "actions/checkout@")
}

func uploadsCheckoutTrace(step workflowStep) bool {
	return strings.HasPrefix(step.Uses, "actions/upload-artifact@") &&
		strings.Contains(step.With["path"], filepath.Base(checkoutTraceLog))
}

// traceProhibition says why a job must not upload the checkout trace, or ""
// for a job that holds nothing that can write or publish. An artifact gets no
// log masking, so only such a job may publish what its Git calls traced.
func traceProhibition(workflow workflowFile, job workflowJob) (string, error) {
	permissions := workflow.Permissions
	switch job.Permissions.Kind {
	case yaml.ScalarNode:
		if job.Permissions.Value != "read-all" {
			return "has permissions " + job.Permissions.Value, nil
		}
		permissions = map[string]string{}
	case yaml.MappingNode:
		permissions = map[string]string{}
		if err := job.Permissions.Decode(&permissions); err != nil {
			return "", err
		}
	}
	if permissions == nil {
		return "declares no permissions", nil
	}
	for scope, access := range permissions {
		if access == "write" {
			return "may write " + scope, nil
		}
	}
	if job.Environment.Kind != 0 {
		return "uses an environment", nil
	}

	values := []map[string]string{workflow.Env, job.Env}
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "actions/create-github-app-token@") {
			return "creates an app token", nil
		}
		values = append(values, step.Env, step.With, map[string]string{"run": step.Run})
	}
	for _, set := range values {
		for _, value := range set {
			if strings.Contains(value, "secrets.") {
				return "reads a secret", nil
			}
		}
	}
	return "", nil
}

// checkoutViolations reports where a workflow or composite action bypasses the
// checkout bound or its trace. name is the file's base name.
func checkoutViolations(name string, data []byte) ([]string, error) {
	var workflow workflowFile
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		return nil, err
	}
	var action budgetFile
	if err := yaml.Unmarshal(data, &action); err != nil {
		return nil, err
	}

	var violations []string
	report := func(format string, args ...any) {
		violations = append(violations, fmt.Sprintf(format, args...))
	}
	if strings.Contains(string(data), "GIT_TRACE_REDACT") {
		report("sets or names GIT_TRACE_REDACT; Git's trace redaction must stay on")
	}
	// Only the workflow env may set these, so that one value reaches every git
	// call that checkout makes.
	overrides := func(where string, env map[string]string, run string) {
		for _, prefix := range []string{"GIT_HTTP_LOW_SPEED", "GIT_TRACE_CURL"} {
			set := strings.Contains(run, prefix)
			for key := range env {
				set = set || strings.HasPrefix(key, prefix)
			}
			if set {
				report("%s overrides %s; only the workflow env sets it", where, prefix)
			}
		}
	}

	for i, step := range action.Runs.Steps {
		overrides("composite step "+step.label(i), step.Env, step.Run)
		if isCheckout(step.Uses) {
			report("composite action checks out; check out in a workflow, whose env bounds it")
		}
	}

	traced := slices.Contains(tracedWorkflows, name)
	checksOut := false
	for jobName, job := range workflow.Jobs {
		where := "job " + jobName
		overrides(where, job.Env, "")
		prohibition, err := traceProhibition(workflow, job)
		if err != nil {
			return nil, err
		}

		// The leading checkouts are the steps before the first other step.
		leading := slices.IndexFunc(job.Steps, func(s workflowStep) bool { return !isCheckout(s.Uses) })
		if leading < 0 {
			leading = len(job.Steps)
		}
		checkoutIDs := map[string]bool{}
		for i, step := range job.Steps {
			overrides(where+" step "+strconv.Itoa(i), step.Env, step.Run)
			if uploadsCheckoutTrace(step) && prohibition != "" {
				report("%s %s, so it must not upload the checkout trace", where, prohibition)
			}
			if isCheckout(step.Uses) {
				checksOut = true
				checkoutIDs[step.ID] = true
				if step.Timeout*60 <= checkoutSeconds {
					report("%s: checkout has %d minutes; its bounded attempts need more than %d seconds", where, step.Timeout, checkoutSeconds)
				}
				// A sparse checkout fetches blobs lazily, in a git checkout that
				// is not retried, unless the retried fetch already has them.
				if step.With["sparse-checkout"] != "" && step.With["filter"] != "blob:limit=1g" {
					report("%s: sparse checkout needs filter blob:limit=1g", where)
				}
				if traced && i > leading {
					report("%s: checkout after other steps is not traced", where)
				}
				if first, ok := strings.CutSuffix(step.ID, retrySuffix); ok {
					if i == 0 || job.Steps[i-1].ID != first || !checkoutRetried(job.Steps[i-1], step) {
						report("%s: step %d does not retry the checkout before it", where, i)
					}
				} else if i+1 == len(job.Steps) || !checkoutRetried(step, job.Steps[i+1]) {
					report("%s: checkout at step %d needs a second attempt: an id, continue-on-error: true and a next step with id <id>-retry, if: steps.<id>.outcome == 'failure' and the same uses, with and timeout", where, i)
				}
				continue
			}

			if len(checkoutIDs) == 0 || !runsAfterFailure.MatchString(step.If) {
				continue
			}
			if !strings.HasPrefix(step.Uses, "./") && !repositoryFile.MatchString(step.Run) {
				continue
			}
			conjuncts := strings.Split(step.If, "&&")
			gated := !strings.Contains(strings.ReplaceAll(step.If, checkedOut, ""), "||") &&
				slices.ContainsFunc(conjuncts, func(c string) bool { return strings.TrimSpace(c) == checkedOut })
			if !gated || !checkoutIDs["checkout"] {
				report("%s: %s can run without a checkout; require %s on a checkout with id checkout", where, cmp.Or(step.Name, step.Uses, "step "+strconv.Itoa(i)), checkedOut)
			}
		}

		if !traced || len(checkoutIDs) == 0 {
			continue
		}
		var upload workflowStep
		if leading > 0 && leading < len(job.Steps) {
			upload = job.Steps[leading]
		}
		if !uploadsCheckoutTrace(upload) || upload.If != "failure()" || upload.With["path"] != checkoutTraceLog ||
			upload.With["name"] != "checkout-git-trace-${{ job.check_run_id }}" {
			report("%s: the step after the leading checkouts must upload the checkout trace on failure()", where)
		}
	}

	if !checksOut {
		return violations, nil
	}
	required := map[string]string{
		"GIT_HTTP_LOW_SPEED_LIMIT": lowSpeedLimit,
		"GIT_HTTP_LOW_SPEED_TIME":  strconv.Itoa(lowSpeedSeconds),
	}
	if traced {
		required["GIT_TRACE_CURL"] = checkoutTraceLog
		required["GIT_TRACE_CURL_NO_DATA"] = "1"
	}
	for key, value := range required {
		if workflow.Env[key] != value {
			report("workflow env %s = %q, want %q", key, workflow.Env[key], value)
		}
	}
	return violations, nil
}

func TestCheckoutWorkflows(t *testing.T) {
	t.Parallel()
	t.Run("repository", func(t *testing.T) {
		root := repoRoot(t)
		actions, err := filepath.Glob(filepath.Join(root, ".github", "actions", "*", "action.yml"))
		if err != nil || len(actions) == 0 {
			t.Fatalf("no composite actions found: %v", err)
		}
		paths := actions
		for _, name := range workflowNames(t) {
			paths = append(paths, filepath.Join(root, ".github", "workflows", name))
		}
		for _, path := range paths {
			violations, err := checkoutViolations(filepath.Base(path), mustReadFile(t, path))
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			rel, _ := filepath.Rel(root, path)
			for _, v := range violations {
				t.Errorf("%s %s", rel, v)
			}
		}

		// A renamed or emptied workflow must not leave the trace rule idle.
		for _, name := range tracedWorkflows {
			workflow, _ := readWorkflow(t, name)
			traces := false
			for _, job := range workflow.Jobs {
				traces = traces || slices.ContainsFunc(job.Steps, uploadsCheckoutTrace)
			}
			if !traces {
				t.Errorf("%s uploads no checkout trace", name)
			}
		}
	})

	const compliant = `on: pull_request
permissions:
  contents: read
env:
  GIT_HTTP_LOW_SPEED_LIMIT: 1
  GIT_HTTP_LOW_SPEED_TIME: 15
  GIT_TRACE_CURL: /tmp/katl-git-curl-trace.log
  GIT_TRACE_CURL_NO_DATA: "1"
jobs:
  build:
    timeout-minutes: 30
    steps:
      - uses: actions/checkout@v7
        id: checkout
        continue-on-error: true
        timeout-minutes: 2
      - uses: actions/checkout@v7
        id: checkout-retry
        if: steps.checkout.outcome == 'failure'
        timeout-minutes: 2
      - name: Upload checkout Git trace
        if: failure()
        timeout-minutes: 2
        uses: actions/upload-artifact@v7
        with:
          name: checkout-git-trace-${{ job.check_run_id }}
          path: /tmp/katl-git-curl-trace.log
      - name: Collect diagnostics
        if: always() && (steps.checkout.outcome == 'success' || steps.checkout-retry.outcome == 'success')
        run: .github/scripts/hosted-vmtest-diagnostics
`
	const upload = `      - name: Upload checkout Git trace
        if: failure()
        timeout-minutes: 2
        uses: actions/upload-artifact@v7
        with:
          name: checkout-git-trace-${{ job.check_run_id }}
          path: /tmp/katl-git-curl-trace.log
`
	// edit replaces old, which the compliant workflow must hold, with new.
	edit := func(old, new string) string {
		if !strings.Contains(compliant, old) {
			t.Fatalf("compliant workflow does not contain %q", old)
		}
		return strings.Replace(compliant, old, new, 1)
	}
	job := func(setting string) string {
		return edit("    timeout-minutes: 30\n", "    timeout-minutes: 30\n"+setting)
	}
	unbounded := func(uses string) string {
		return "on: push\njobs:\n  build:\n    steps:\n      - uses: " + uses + "\n        timeout-minutes: 2\n"
	}
	const first = "        id: checkout\n        continue-on-error: true\n        timeout-minutes: 2\n"
	const retry = `      - uses: actions/checkout@v7
        id: checkout-retry
        if: steps.checkout.outcome == 'failure'
        timeout-minutes: 2
`
	const needsRetry = "needs a second attempt"
	const strayRetry = "does not retry the checkout before it"
	const bound = "workflow env GIT_HTTP_LOW_SPEED_TIME"
	const missingUpload = "must upload the checkout trace on failure()"
	const forbidden = "so it must not upload the checkout trace"

	for _, tc := range []struct {
		name     string
		file     string
		workflow string
		want     string
	}{
		{"compliant", "ci.yml", compliant, ""},
		{"no stall window", "ci.yml", edit("  GIT_HTTP_LOW_SPEED_TIME: 15\n", ""), bound},
		{"longer stall window", "ci.yml", edit("TIME: 15", "TIME: 600"), bound},
		{"disabled speed limit", "ci.yml", edit("LIMIT: 1", "LIMIT: 0"), "workflow env GIT_HTTP_LOW_SPEED_LIMIT"},
		{"checkout in another case", "other.yml", unbounded("Actions/Checkout@v7"), bound},
		{"checkout pinned to a commit", "other.yml", unbounded("actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"), bound},
		{"checkout in a composite action", "action.yml", "runs:\n  using: composite\n  steps:\n    - uses: actions/checkout@v7\n", "composite action checks out"},
		{"job override", "ci.yml", job("    env:\n      GIT_HTTP_LOW_SPEED_TIME: 600\n"), "overrides GIT_HTTP_LOW_SPEED"},
		{"step override", "ci.yml", edit("        id: checkout\n", "        id: checkout\n        env:\n          GIT_HTTP_LOW_SPEED_LIMIT: 0\n"), "overrides GIT_HTTP_LOW_SPEED"},
		{"override through the job environment file", "ci.yml", compliant + "      - run: echo GIT_HTTP_LOW_SPEED_TIME=600 >> \"$GITHUB_ENV\"\n", "overrides GIT_HTTP_LOW_SPEED"},
		{"traced request bodies", "ci.yml", edit(`NO_DATA: "1"`, `NO_DATA: "0"`), "workflow env GIT_TRACE_CURL_NO_DATA"},
		{"trace data override", "ci.yml", job("    env:\n      GIT_TRACE_CURL_NO_DATA: \"0\"\n"), "overrides GIT_TRACE_CURL"},
		{"redaction setting", "ci.yml", edit("env:\n", "env:\n  GIT_TRACE_REDACT: 0\n"), "redaction must stay on"},
		{"checkout too short to retry", "ci.yml", edit(first, strings.Replace(first, "minutes: 2", "minutes: 1", 1)), "checkout has 1 minutes"},
		{"lazy sparse checkout", "ci.yml", edit("        id: checkout\n", "        id: checkout\n        with:\n          sparse-checkout: scripts\n"), "needs filter blob:limit=1g"},
		{"checkout without a second attempt", "ci.yml", edit(retry, ""), needsRetry},
		{"first attempt that ends the job", "ci.yml", edit("        continue-on-error: true\n", ""), needsRetry},
		{"second attempt that always runs", "ci.yml", edit("        if: steps.checkout.outcome == 'failure'\n", ""), needsRetry},
		{"second attempt on the conclusion", "ci.yml", edit("outcome == 'failure'", "conclusion == 'failure'"), needsRetry},
		{"second attempt that may fail", "ci.yml", edit("id: checkout-retry\n", "id: checkout-retry\n        continue-on-error: true\n"), needsRetry},
		{"second attempt of another ref", "ci.yml", edit(retry, retry+"        with:\n          ref: main\n"), needsRetry},
		{"second attempt alone", "ci.yml", edit("id: checkout\n", "id: other\n"), strayRetry},
		{"diagnostics without the gate", "ci.yml", edit(" && (steps.checkout.outcome == 'success' || steps.checkout-retry.outcome == 'success')", ""), "can run without a checkout"},
		{"gate on the first attempt only", "ci.yml", edit("(steps.checkout.outcome == 'success' || steps.checkout-retry.outcome == 'success')", "steps.checkout.outcome == 'success'"), "can run without a checkout"},
		{"gate made optional", "ci.yml", edit("always() && (", "always() || ("), "can run without a checkout"},
		{"gate on a missing id", "ci.yml", edit("        id: checkout\n", ""), "can run without a checkout"},
		{"job missing the upload", "ci.yml", edit(upload, ""), missingUpload},
		{"upload that always runs", "ci.yml", edit("if: failure()", "if: always()"), missingUpload},
		{"step before the upload", "ci.yml", edit(upload, "      - run: make\n"+upload), missingUpload},
		{"checkout after the upload", "ci.yml", edit(upload, upload+"      - uses: actions/checkout@v7\n        timeout-minutes: 2\n"), "is not traced"},
		{"untraced workflow", "other.yml", edit(upload, ""), ""},
		{"writing job with the upload", "ci.yml", job("    permissions:\n      statuses: write\n"), forbidden},
		{"write-all job with the upload", "ci.yml", job("    permissions: write-all\n"), forbidden},
		{"inherited write permission with the upload", "ci.yml", edit("contents: read", "contents: write"), forbidden},
		{"unspecified permissions with the upload", "ci.yml", edit("permissions:\n  contents: read\n", ""), forbidden},
		{"environment job with the upload", "ci.yml", job("    environment: release\n"), forbidden},
		{"app token job with the upload", "ci.yml", compliant + "      - uses: actions/create-github-app-token@v3\n", forbidden},
		{"secret job with the upload", "ci.yml", compliant + "      - run: make\n        env:\n          KEY: ${{ secrets.KEY }}\n", forbidden},
		{"publishing job with the upload outside the traced workflows", "release.yml", job("    permissions:\n      packages: write\n"), forbidden},
		{"publishing job outside the traced workflows", "release.yml", strings.Replace(job("    permissions:\n      packages: write\n"), upload, "", 1), ""},
		{"publishing job in a traced workflow", "ci.yml", strings.Replace(job("    permissions:\n      packages: write\n"), upload, "", 1), missingUpload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := checkoutViolations(tc.file, []byte(tc.workflow))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(violations) != 0 {
					t.Errorf("violations %q; want none", violations)
				}
				return
			}
			if !slices.ContainsFunc(violations, func(v string) bool { return strings.Contains(v, tc.want) }) {
				t.Errorf("violations %q; want one containing %q", violations, tc.want)
			}
		})
	}
}

// The workflow env relies on Git aborting a transfer that goes silent while it
// leaves a slow one alone. The stall window is shortened to keep the test fast.
func TestCheckoutLowSpeedBound(t *testing.T) {
	const window = 3 * time.Second
	fetch := func(t *testing.T, url string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		env := append(gittest.Env(os.Environ(), dir),
			"no_proxy=127.0.0.1", "NO_PROXY=127.0.0.1",
			"GIT_HTTP_LOW_SPEED_LIMIT="+lowSpeedLimit,
			"GIT_HTTP_LOW_SPEED_TIME="+strconv.Itoa(int(window.Seconds())),
		)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var output []byte
		for _, args := range [][]string{{"init", "--quiet"}, {"fetch", "--depth=1", url, "HEAD"}} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir, cmd.Env = dir, env
			cmd.WaitDelay = time.Second
			var err error
			if output, err = cmd.CombinedOutput(); err != nil {
				return string(output), err
			}
		}
		return string(output), nil
	}

	t.Run("aborts a silent server", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan []net.Conn)
		go func() {
			var held []net.Conn
			for {
				conn, err := listener.Accept()
				if err != nil {
					accepted <- held
					return
				}
				held = append(held, conn)
			}
		}()
		t.Cleanup(func() {
			listener.Close()
			for _, conn := range <-accepted {
				conn.Close()
			}
		})

		output, err := fetch(t, "http://"+listener.Addr().String()+"/repo.git")
		if err == nil || !strings.Contains(output, "Operation too slow") {
			t.Fatalf("fetch from a silent server: %v, want Git's low-speed abort:\n%s", err, output)
		}
	})

	t.Run("keeps a slow transfer", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(root, "source")
		env := gittest.Env(os.Environ(), source)
		git := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir, cmd.Env = root, env
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, output)
			}
		}
		git("init", "--quiet", source)
		// Random content does not compress, so the pack takes several windows.
		blob := make([]byte, 4096)
		if _, err := rand.Read(blob); err != nil {
			t.Fatal(err)
		}
		writeArtifact(t, source, "blob", string(blob))
		git("-C", source, "add", "blob")
		git("-C", source, "commit", "--quiet", "-m", "blob")

		backend := &cgi.Handler{
			Path: workstationtest.Tool(t, "git"),
			Args: []string{"http-backend"},
			Env:  append(gittest.Env(nil, source), "GIT_PROJECT_ROOT="+root, "GIT_HTTP_EXPORT_ALL=1"),
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backend.ServeHTTP(trickle{w}, r)
		}))
		defer server.Close()

		started := time.Now()
		output, err := fetch(t, server.URL+"/source/.git")
		if err != nil {
			t.Fatalf("slow fetch failed: %v\n%s", err, output)
		}
		if elapsed := time.Since(started); elapsed < 2*window {
			t.Errorf("fetch took %s, too fast to show that a slow transfer outlasts the %s window", elapsed, window)
		}
	})
}

// trickle sends a response 128 bytes at a time, five times a second.
type trickle struct{ http.ResponseWriter }

func (w trickle) Write(data []byte) (int, error) {
	var sent int
	for chunk := range slices.Chunk(data, 128) {
		n, err := w.ResponseWriter.Write(chunk)
		sent += n
		if err != nil {
			return sent, err
		}
		w.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
	}
	return sent, nil
}

func requireTrustedCheckout(t *testing.T, name string, job workflowJob) {
	t.Helper()
	checkout := job.Steps[0]
	if !isCheckout(checkout.Uses) || checkout.With["ref"] != "refs/heads/main" || checkout.With["persist-credentials"] != "false" {
		t.Fatalf("%s must check out trusted main without persisting its credential", name)
	}
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "actions/cache") || strings.HasPrefix(step.Uses, "actions/setup-go@") && step.With["cache"] != "false" {
			t.Fatalf("%s restores a shared build cache: %s", name, step.Uses)
		}

	}
}
