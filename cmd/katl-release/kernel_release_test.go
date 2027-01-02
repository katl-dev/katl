package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/automationpr"
	"github.com/katl-dev/katl/internal/kernelrelease"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/katl-dev/katl/internal/runstatus"
)

const (
	oldKernel   = "6.18.60-200.fc44.x86_64"
	newKernel   = "6.18.61-200.fc44.x86_64"
	nextKernel  = "6.18.62-200.fc44.x86_64"
	standard    = "7.1.10-200.fc44.x86_64"
	ltsLock     = "kernels/fedora-44/x86_64/lts.json"
	stdLock     = "kernels/fedora-44/x86_64/standard.json"
	patchBranch = "release/2026.12.2"
	trainBranch = "release/2027.1.0"

	patchIssue = "release: v2026.12.2 kernel release is blocked"
	trainIssue = "release: v2027.1.0 kernel release is blocked"
)

// kernelWorld is a repository with v2026.12.1 published from a release branch
// that main does not reach, and a newer LTS kernel on main. It serves the
// reads and writes of a pass, and its methods do what GitHub Actions, CI and
// the merge of a pull request do between passes.
type kernelWorld struct {
	t      *testing.T
	now    time.Time
	seq    int
	trees  map[string]map[string]string // by commit or tree
	parent map[string]string
	refs   map[string]string // "heads/main", "tags/v2026.12.1"

	published []string
	runs      []*worldRun
	pulls     []*worldPull
	checks    map[string]string // by commit
	issues    []*worldIssue
	// finals holds the Release run that qualified the final of a version.
	finals map[string]*worldRun
	// publishers are the branches that may use the environment that publishes
	// without approval.
	publishers []string
	// refused overrides the release decision of a version.
	refused map[string]releasestate.Decision
	// unreadable fails reads of an endpoint.
	unreadable map[string]error

	writes []string
}

type worldRun struct {
	id                       int64
	workflow, branch, head   string
	title, status, concluded string
	inputs                   map[string]string
	byPerson                 bool
}

type worldPull struct {
	number                  int
	head, base, state, body string
	auto                    string
	created                 time.Time
	merged                  bool
}

type worldIssue struct {
	number             int
	title, body, state string
	labels             []string
}

func newKernelWorld(t *testing.T) *kernelWorld {
	w := &kernelWorld{
		t: t, now: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC),
		trees: map[string]map[string]string{}, parent: map[string]string{}, refs: map[string]string{},
		checks: map[string]string{}, refused: map[string]releasestate.Decision{}, unreadable: map[string]error{},
		finals: map[string]*worldRun{}, publishers: []string{"main"},
	}
	base := w.commit("", map[string]string{
		"mkosi.conf":        "[Distribution]\nDistribution=fedora\nRelease=44\n",
		ltsLock:             lockContent(t, "lts", oldKernel),
		stdLock:             lockContent(t, "standard", standard),
		upgradeBaselineFile: "v2026.12.0\n",
	})
	released := w.commit(base, map[string]string{"docs/releases/2026.12.1.md": "notes\n"})
	w.refs["heads/release/2026.12.1"] = released
	w.refs["tags/v2026.12.1"] = released
	w.published = []string{"v2026.12.1"}
	w.refs["heads/main"] = w.commit(base, map[string]string{
		ltsLock: lockContent(t, "lts", newKernel), upgradeBaselineFile: "v2026.12.1\n",
	})
	return w
}

// candidate adds release/2027.1.0, cut from main before the new kernel, with
// its first candidate published at the head.
func (w *kernelWorld) candidate() {
	head := w.commit(w.parent[w.refs["heads/main"]], map[string]string{"feature": "yes\n", upgradeBaselineFile: "v2026.12.1\n"})
	w.refs["heads/"+trainBranch] = head
	w.refs["tags/v2027.1.0-rc.1"] = head
}

func lockContent(t *testing.T, flavour, kernel string) string {
	t.Helper()
	names, err := kernelrelease.Names(flavour)
	if err != nil {
		t.Fatal(err)
	}
	lock := kernelrelease.Lock{
		Set:       kernelrelease.Set{SchemaVersion: 1, FedoraRelease: "44", Architecture: "x86_64", Flavour: flavour, KernelRelease: kernel},
		Reference: "ghcr.io/katl-dev/kernels@sha256:" + strings.Repeat("a", 64),
	}
	for i, name := range names {
		pkg := kernelrelease.Package{Name: name, NEVRA: name + "-0:" + kernel, SourceURL: "https://example.invalid/" + name}
		pkg.Role, pkg.MediaType, pkg.FileName = "runtime", kernelrelease.RPMMediaType, name+"-"+kernel+".rpm"
		pkg.Digest, pkg.SizeBytes = "sha256:"+strings.Repeat("b", 64), 1
		if i == len(names)-1 {
			pkg.Role = "build"
		}
		lock.Packages = append(lock.Packages, pkg)
	}
	data, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (w *kernelWorld) commit(parent string, changes map[string]string) string {
	w.seq++
	sha := fmt.Sprintf("%040x", w.seq)
	files := maps.Clone(w.trees[parent])
	if files == nil {
		files = map[string]string{}
	}
	maps.Copy(files, changes)
	w.trees[sha], w.parent[sha] = files, parent
	return sha
}

// land commits changes to a branch, as a merged pull request does.
func (w *kernelWorld) land(branch string, changes map[string]string) {
	w.refs["heads/"+branch] = w.commit(w.refs["heads/"+branch], changes)
}

func (w *kernelWorld) file(branch, path string) string {
	return w.trees[w.refs["heads/"+branch]][path]
}

func (w *kernelWorld) newPass() *kernelPass {
	r := &reader{server: "https://github.com", repository: "katl-dev/katl", read: w.read, delay: time.Nanosecond, self: 999}
	r.gh = w.gh("workflow token")
	proposals := *r
	proposals.gh = w.gh("automation App")
	return &kernelPass{r: r, proposals: &proposals, call: w.call, now: func() time.Time { return w.now }, decide: w.decide}
}

func (w *kernelWorld) pass() (string, error) {
	w.t.Helper()
	pass := w.newPass()
	var out bytes.Buffer
	err := pass.run(context.Background(), &out)
	return out.String(), err
}

func (w *kernelWorld) mustPass() string {
	w.t.Helper()
	out, err := w.pass()
	if err != nil {
		w.t.Fatalf("pass: %v\n%s", err, out)
	}
	return out
}

func notFoundError() error { return &apiError{status: 404, text: "gh: Not Found (HTTP 404)"} }

func (w *kernelWorld) read(_ context.Context, endpoint string, _ bool, accept string) ([]byte, error) {
	endpoint = strings.TrimPrefix(endpoint, repoPrefix)
	if err := w.unreadable[endpoint]; err != nil {
		return nil, err
	}
	path, rawQuery, _ := strings.Cut(endpoint, "?")
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		w.t.Fatalf("query of %s: %v", endpoint, err)
	}
	encode := func(value any) ([]byte, error) { return json.Marshal(value) }
	page := func(value any) ([]byte, error) { return encode([]any{value}) }

	switch {
	case path == "environments/release-kernel":
		return encode(map[string]any{"deployment_branch_policy": map[string]any{"custom_branch_policies": true}})
	case path == "environments/release-kernel/deployment-branch-policies":
		policies := []any{}
		for _, branch := range w.publishers {
			policies = append(policies, map[string]any{"name": branch, "type": "branch"})
		}
		return encode(map[string]any{"branch_policies": policies})
	case path == "actions/workflows/release.yml":
		return encode(map[string]any{})
	case path == "releases":
		releases := []any{}
		for _, tag := range w.published {
			releases = append(releases, map[string]any{"tag_name": tag, "prerelease": strings.Contains(tag, "-rc.")})
		}
		return page(releases)
	case strings.HasPrefix(path, "git/matching-refs/"):
		prefix := strings.TrimPrefix(path, "git/matching-refs/")
		refs := []any{}
		for _, name := range slices.Sorted(maps.Keys(w.refs)) {
			if strings.HasPrefix(name, prefix) {
				refs = append(refs, map[string]any{"ref": "refs/" + name, "object": map[string]any{"sha": w.refs[name], "type": "commit"}})
			}
		}
		return page(refs)
	case strings.HasPrefix(path, "contents/"):
		content, ok := w.trees[query.Get("ref")][strings.TrimPrefix(path, "contents/")]
		if !ok {
			return nil, notFoundError()
		}
		if accept != "application/vnd.github.raw" {
			w.t.Fatalf("read %s without the raw media type", endpoint)
		}
		return []byte(content), nil
	case strings.HasPrefix(path, "compare/"):
		base, head, _ := strings.Cut(strings.TrimPrefix(path, "compare/"), "...")
		return encode(w.compare(base, head))
	case strings.HasPrefix(path, "actions/workflows/") && strings.HasSuffix(path, "/runs"):
		workflow := strings.TrimSuffix(strings.TrimPrefix(path, "actions/workflows/"), "/runs")
		runs := []any{}
		for _, run := range w.runs {
			status := query.Get("status")
			if run.workflow == workflow && run.branch == query.Get("branch") && (status == "" || status == run.status) {
				runs = append(runs, runJSON(run))
			}
		}
		return page(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	case strings.HasPrefix(path, "actions/runs/"):
		for _, run := range w.runs {
			if path == fmt.Sprintf("actions/runs/%d", run.id) {
				return encode(runJSON(run))
			}
		}
		return nil, notFoundError()
	case path == "pulls":
		pulls := []any{}
		for _, pull := range w.pulls {
			if pull.base != query.Get("base") {
				continue
			}
			var merged any
			if pull.merged {
				merged = w.now
			}
			pulls = append(pulls, map[string]any{
				"number": pull.number, "html_url": pullURL(pull.number), "state": pull.state,
				"created_at": pull.created, "merged_at": merged,
				"head": map[string]any{"ref": pull.head, "repo": map[string]any{"full_name": "katl-dev/katl"}},
			})
		}
		return page(pulls)
	case strings.HasPrefix(path, "commits/") && strings.HasSuffix(path, "/check-runs"):
		checks := []any{}
		commit := strings.TrimSuffix(strings.TrimPrefix(path, "commits/"), "/check-runs")
		if conclusion := w.checks[commit]; conclusion != "" && query.Get("check_name") == "CI (release)" {
			checks = append(checks, map[string]any{"conclusion": conclusion})
		}
		return encode(map[string]any{"check_runs": checks})
	case path == "issues":
		issues := []any{}
		for _, issue := range w.issues {
			wanted := strings.Split(query.Get("labels"), ",")
			if issue.state != query.Get("state") || slices.ContainsFunc(wanted, func(label string) bool { return !slices.Contains(issue.labels, label) }) {
				continue
			}
			issues = append(issues, map[string]any{"number": issue.number, "title": issue.title, "body": issue.body})
		}
		return page(issues)
	}
	w.t.Fatalf("unexpected read %s", endpoint)
	return nil, nil
}

func (w *kernelWorld) compare(base, head string) map[string]any {
	if base == "main" || head == "main" {
		w.t.Fatalf("compare %s...%s names a branch", base, head)
	}
	descends := func(a, b string) bool {
		for ; a != ""; a = w.parent[a] {
			if a == b {
				return true
			}
		}
		return false
	}
	status := "diverged"
	switch {
	case base == head:
		status = "identical"
	case descends(head, base):
		status = "ahead"
	case descends(base, head):
		status = "behind"
	}
	files := []any{}
	for name, content := range w.trees[head] {
		if w.trees[base][name] != content {
			files = append(files, map[string]any{"filename": name})
		}
	}
	return map[string]any{"status": status, "files": files}
}

func runJSON(run *worldRun) map[string]any {
	repository := map[string]any{"full_name": "katl-dev/katl"}
	actor := map[string]any{"login": "github-actions[bot]", "type": "Bot", "id": 41898282}
	if run.byPerson {
		actor = map[string]any{"login": "maintainer", "type": "User", "id": 1}
	}
	return map[string]any{
		"actor": actor,
		"id":    run.id, "run_attempt": 1, "head_branch": run.branch, "head_sha": run.head, "event": "workflow_dispatch",
		"path": ".github/workflows/" + run.workflow, "status": run.status, "conclusion": run.concluded,
		"display_title": run.title, "html_url": runURL(run.id), "repository": repository, "head_repository": repository,
	}
}

func runURL(id int64) string {
	return fmt.Sprintf("https://github.com/katl-dev/katl/actions/runs/%d", id)
}
func pullURL(number int) string {
	return fmt.Sprintf("https://github.com/katl-dev/katl/pull/%d", number)
}

func (w *kernelWorld) gh(identity string) automationpr.Runner {
	return func(_ context.Context, input []byte, args ...string) ([]byte, error) {
		w.t.Helper()
		proposes := func() {
			if identity != "automation App" {
				w.t.Errorf("%s ran gh %q: CI does not start for its pull requests", identity, args)
			}
		}
		if args[0] == "pr" {
			proposes()
			number, _ := strconv.Atoi(args[2])
			pull := w.pulls[number-1]
			if !slices.Contains(args, "--auto") || args[slices.Index(args, "--match-head-commit")+1] != w.refs["heads/"+pull.head] {
				w.t.Errorf("merge %q does not wait for checks at the head", args)
			}
			pull.auto = w.refs["heads/"+pull.head]
			return nil, nil
		}

		method, endpoint := args[2], strings.TrimPrefix(args[3], repoPrefix)
		var body struct {
			Ref, SHA, Title, Head, Base, Body, Message, State string
			Labels                                            []string
			Parents                                           []string
			Tree                                              json.RawMessage
			BaseTree                                          string `json:"base_tree"`
		}
		if input != nil {
			if err := json.Unmarshal(input, &body); err != nil {
				w.t.Fatalf("body of %s %s: %v", method, endpoint, err)
			}
		}
		path, _, _ := strings.Cut(endpoint, "?")
		if method != "GET" {
			w.writes = append(w.writes, method+" "+path)
			if strings.HasPrefix(path, "issues") || strings.HasPrefix(path, "actions/") {
				if identity != "workflow token" {
					w.t.Errorf("%s wrote %s", identity, path)
				}
			} else {
				proposes()
			}
		}
		answer := func(value any) ([]byte, error) { return json.Marshal(value) }

		switch {
		case method == "POST" && strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/cancel"):
			id, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(path, "actions/runs/"), "/cancel"))
			w.runs[id-1].status, w.runs[id-1].concluded = "completed", "cancelled"
			return nil, nil
		case method == "GET" && strings.HasPrefix(path, "git/commits/"):
			sha := strings.TrimPrefix(path, "git/commits/")
			return answer(map[string]any{"tree": map[string]any{"sha": sha}, "parents": []any{map[string]any{"sha": w.parent[sha]}}})
		case method == "POST" && path == "git/trees":
			var entries []struct{ Path, Content string }
			if err := json.Unmarshal(body.Tree, &entries); err != nil {
				w.t.Fatal(err)
			}
			changes := map[string]string{}
			for _, entry := range entries {
				changes[entry.Path] = entry.Content
			}
			return answer(map[string]any{"sha": w.commit(body.BaseTree, changes)})
		case method == "POST" && path == "git/commits":
			var tree string
			if err := json.Unmarshal(body.Tree, &tree); err != nil {
				w.t.Fatal(err)
			}
			return answer(map[string]any{"sha": w.commit(body.Parents[0], w.trees[tree])})
		case method == "GET" && strings.HasPrefix(path, "git/ref/heads/"):
			sha, ok := w.refs[strings.TrimPrefix(path, "git/ref/")]
			if !ok {
				return nil, notFoundError()
			}
			return answer(map[string]any{"object": map[string]any{"sha": sha}})
		case method == "GET" && strings.HasPrefix(path, "contents/"):
			_, ref, _ := strings.Cut(endpoint, "?ref=")
			content := w.trees[ref][strings.TrimPrefix(path, "contents/")]
			return answer(map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(content))})
		case method == "POST" && path == "git/refs":
			w.refs[strings.TrimPrefix(body.Ref, "refs/")] = body.SHA
			return nil, nil
		case method == "DELETE" && strings.HasPrefix(path, "git/refs/heads/"):
			delete(w.refs, strings.TrimPrefix(path, "git/refs/"))
			return nil, nil
		case method == "POST" && path == "pulls":
			pull := &worldPull{number: len(w.pulls) + 1, head: body.Head, base: body.Base, body: body.Body, state: "open", created: w.now}
			w.pulls = append(w.pulls, pull)
			return answer(map[string]any{"number": pull.number, "html_url": pullURL(pull.number), "head": map[string]any{"sha": w.refs["heads/"+body.Head]}})
		case method == "PATCH" && strings.HasPrefix(path, "pulls/"):
			number, _ := strconv.Atoi(strings.TrimPrefix(path, "pulls/"))
			w.pulls[number-1].state = body.State
			return nil, nil
		case method == "POST" && path == "issues":
			w.issues = append(w.issues, &worldIssue{number: len(w.issues) + 1, title: body.Title, body: body.Body, labels: body.Labels, state: "open"})
			return nil, nil
		case method == "PATCH" && strings.HasPrefix(path, "issues/"):
			number, _ := strconv.Atoi(strings.TrimPrefix(path, "issues/"))
			issue := w.issues[number-1]
			if body.State != "" {
				issue.state = body.State
			}
			if body.Body != "" {
				issue.body = body.Body
			}
			return nil, nil
		}
		w.t.Fatalf("unexpected gh %q", args)
		return nil, nil
	}
}

func (w *kernelWorld) call(name string, args ...string) ([]byte, error) {
	switch {
	case name == "env" && len(args) == 2 && args[1] == "scripts/fedora-release":
		return exec.Command("env", args[0], "../../scripts/fedora-release").Output()
	case name == "gh" && args[0] == "workflow" && args[1] == "run":
		run := &worldRun{id: int64(len(w.runs) + 1), workflow: args[2], status: "queued", inputs: map[string]string{}}
		for i := 3; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--ref":
				run.branch = args[i+1]
			case "-f":
				key, value, _ := strings.Cut(args[i+1], "=")
				run.inputs[key] = value
			}
		}
		run.head = w.refs["heads/"+run.branch]
		w.requireInputs(run)
		if version := run.inputs["kernel-release"]; version != "" {
			run.title = fmt.Sprintf(releasestate.KernelPublicationTitle, version, run.inputs["kernel-commit"])
		}
		if run.workflow == "cut-release.yml" {
			run.title = "Cut release " + run.inputs["version"] + " at " + run.inputs["revision"]
		}
		w.runs = append(w.runs, run)
		w.writes = append(w.writes, "dispatch "+run.workflow)
		return []byte(runURL(run.id) + "\n"), nil
	}
	w.t.Fatalf("unexpected command %s %q", name, args)
	return nil, nil
}

// requireInputs refuses a dispatch with an input the workflow does not declare,
// as GitHub does.
func (w *kernelWorld) requireInputs(run *worldRun) {
	w.t.Helper()
	data, err := os.ReadFile("../../.github/workflows/" + run.workflow)
	if err != nil {
		w.t.Fatal(err)
	}
	var workflow struct {
		On struct {
			Dispatch struct {
				Inputs map[string]any
			} `yaml:"workflow_dispatch"`
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		w.t.Fatal(err)
	}
	for name := range run.inputs {
		if _, declared := workflow.On.Dispatch.Inputs[name]; !declared {
			w.t.Fatalf("%s declares no input %q", run.workflow, name)
		}
	}
}

// decide stands for the release state machine: a candidate for a head without
// one, then the final, and the record of a final that qualified at the head.
func (w *kernelWorld) decide(_ context.Context, version releaseversion.Version) (releasestate.Decision, releasestate.Inputs, error) {
	branch := releasestate.Branch(version)
	head := w.refs["heads/"+branch]
	inputs := releasestate.Inputs{Head: head}
	rc := ""
	for n := 1; ; n++ {
		tag := version.Candidate(uint64(n)).Tag()
		commit, ok := w.refs["tags/"+tag]
		if !ok {
			break
		}
		rc = commit
		inputs.Tags = append(inputs.Tags, releasestate.Tag{Name: tag, Commit: commit})
	}
	for _, run := range w.runs {
		if run.workflow == "release.yml" && run.branch == branch && run.status != "completed" {
			inputs.Active = &releasestate.ActiveRun{URL: runURL(run.id), ApprovalPending: run.status == "waiting"}
		}
	}
	if decision, ok := w.refused[version.String()]; ok {
		return decision, inputs, nil
	}
	decision := releasestate.Decision{Action: releasestate.Candidate, Version: version.String(), Commit: head}
	if rc != head {
		return decision, inputs, nil
	}
	decision.Action = releasestate.Final
	if run := w.finals[version.String()]; run != nil && run.head == head {
		attempt := runstatus.Attempt{Run: run.id, Number: 1}
		decision.FinalRecord = &releasestate.RecordSummary{
			Attempt: attempt, Tag: version.Tag(), Commit: head, Phase: releasestate.Qualified,
			Digest: finalFixtureDigest, URL: fmt.Sprintf("%s/attempts/1", runURL(run.id)),
		}
		inputs.Attempts = map[runstatus.Attempt]releasestate.Attempt{attempt: {
			Run:  runstatus.Run{ID: run.id, Attempt: 1, Status: run.status, SHA: head},
			Jobs: w.finalJobs(run), JobsComplete: true,
		}}
	}
	return decision, inputs, nil
}

func (w *kernelWorld) finalJobs(run *worldRun) []releasestate.Job {
	listed := releaseCommitJobs(run.id)
	for _, job := range listed {
		job["head_sha"] = run.head
	}
	data, err := json.Marshal(listed)
	if err != nil {
		w.t.Fatal(err)
	}
	var jobs []releasestate.Job
	if err := json.Unmarshal(data, &jobs); err != nil {
		w.t.Fatal(err)
	}
	return jobs
}

// qualifyFinal records that the running final qualified and leaves the run in
// status: waiting for approval, or concluded.
func (w *kernelWorld) qualifyFinal(branch, status, conclusion string) *worldRun {
	w.t.Helper()
	run := w.running("release.yml", branch)
	run.status, run.concluded = status, conclusion
	w.finals[strings.TrimPrefix(branch, "release/")] = run
	return run
}

// confirm is what the publication job asks before it publishes a version.
func (w *kernelWorld) confirm(version string) (releasestate.RecordSummary, error) {
	w.t.Helper()
	parsed, err := releaseversion.Parse(version)
	if err != nil {
		w.t.Fatal(err)
	}
	return w.newPass().confirm(context.Background(), parsed, w.refs["heads/release/"+version])
}

// publish finishes the running publication as its job would, publishing only
// what the job confirms.
func (w *kernelWorld) publish() {
	w.t.Helper()
	run := w.running("release.yml", "main")
	version := run.inputs["kernel-release"]
	if _, err := w.confirm(version); err != nil {
		w.t.Fatalf("publication of %s refused: %v", version, err)
	}
	run.status, run.concluded = "completed", "success"
	w.refs["tags/v"+version] = run.inputs["kernel-commit"]
	w.published = append(w.published, "v"+version)
}

func (w *kernelWorld) running(workflow, branch string) *worldRun {
	w.t.Helper()
	for _, run := range w.runs {
		if run.workflow == workflow && run.branch == branch && run.status != "completed" {
			return run
		}
	}
	w.t.Fatalf("no %s run is working on %s; dispatched %q", workflow, branch, w.dispatches())
	return nil
}

func (w *kernelWorld) finishCut(conclusion string) {
	w.t.Helper()
	run := w.running("cut-release.yml", "main")
	run.status, run.concluded = "completed", conclusion
	if conclusion == "success" {
		// next.md is empty at a final tag, so the cut adds only the record of
		// the version.
		version := run.inputs["version"]
		w.refs["heads/release/"+version] = w.commit(run.inputs["revision"], map[string]string{releaseVersionFile: version + "\n"})
	}
}

func (w *kernelWorld) finishRelease(branch, conclusion string) {
	w.t.Helper()
	run := w.running("release.yml", branch)
	version, err := releaseversion.Parse(strings.TrimPrefix(branch, "release/"))
	if err != nil {
		w.t.Fatal(err)
	}
	run.status = "queued"
	decision, inputs, _ := w.decide(context.Background(), version)
	run.status, run.concluded = "completed", conclusion
	if conclusion != "success" {
		return
	}
	tag := version.Candidate(uint64(len(inputs.Tags) + 1)).Tag()
	if decision.Action == releasestate.Final {
		// A final that a pass started is not published by its own run.
		w.finals[version.String()] = run
		if !run.byPerson {
			return
		}
		tag = version.Tag()
	}
	w.refs["tags/"+tag] = run.head
	w.published = append(w.published, tag)
}

// merge squashes a pull request whose required check passed onto its base.
func (w *kernelWorld) merge(number int) {
	w.t.Helper()
	pull := w.pulls[number-1]
	head := w.refs["heads/"+pull.head]
	if pull.state != "open" || pull.auto != head || w.parent[head] != w.refs["heads/"+pull.base] {
		w.t.Fatalf("pull request %d cannot merge: %+v", number, pull)
	}
	w.land(pull.base, w.trees[head])
	delete(w.refs, "heads/"+pull.head)
	pull.state, pull.merged = "closed", true
}

func (w *kernelWorld) dispatches() []string {
	var got []string
	for _, run := range w.runs {
		if run.workflow == "cut-release.yml" {
			got = append(got, "cut "+run.inputs["version"])
		} else if version := run.inputs["kernel-release"]; version != "" {
			got = append(got, "publish "+version)
		} else {
			got = append(got, "release "+run.branch)
		}
	}
	return got
}

func (w *kernelWorld) openIssues() []string {
	var titles []string
	for _, issue := range w.issues {
		if issue.state == "open" {
			titles = append(titles, issue.title)
		}
	}
	return titles
}

func (w *kernelWorld) openPulls() []string {
	var bases []string
	for _, pull := range w.pulls {
		if pull.state == "open" {
			bases = append(bases, pull.base)
		}
	}
	return bases
}

// idle runs another pass and requires that it changes nothing.
func (w *kernelWorld) idle() {
	w.t.Helper()
	before := slices.Clone(w.writes)
	out := w.mustPass()
	// Proposing again only finds what exists and enables auto-merge again.
	if !slices.Equal(w.writes, before) {
		w.t.Fatalf("repeated pass wrote %q\n%s", w.writes[len(before):], out)
	}
}

func (w *kernelWorld) expect(dispatches, pulls, issues []string) {
	w.t.Helper()
	if got := w.dispatches(); !slices.Equal(got, dispatches) {
		w.t.Fatalf("dispatched %q, want %q", got, dispatches)
	}
	if got := w.openPulls(); !slices.Equal(got, pulls) {
		w.t.Fatalf("open pull requests into %q, want %q", got, pulls)
	}
	if got := w.openIssues(); !slices.Equal(got, issues) {
		w.t.Fatalf("open issues %q, want %q", got, issues)
	}
}

// patched takes a patch of the stable release up to its dispatched candidate.
func (w *kernelWorld) patched() {
	w.t.Helper()
	w.mustPass()
	w.finishCut("success")
	w.mustPass()
	w.merge(len(w.pulls))
	w.mustPass()
}

func TestKernelReleasePatchesStable(t *testing.T) {
	w := newKernelWorld(t)
	stable := w.refs["tags/v2026.12.1"]

	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, nil, nil)
	if got := w.runs[0].inputs["revision"]; got != stable {
		t.Fatalf("patch cut from %s, want the stable release %s", got, stable)
	}
	w.idle()
	w.finishCut("success")

	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, []string{patchBranch}, nil)
	w.idle()
	if !strings.Contains(w.pulls[0].body, "Release-Note: kernel: update LTS to "+newKernel+"\nRelease-Note-Key: kernel-lts\n") {
		t.Errorf("backport body lacks its release note:\n%s", w.pulls[0].body)
	}
	w.merge(1)
	main := w.refs["heads/main"]
	if w.file(patchBranch, ltsLock) != w.trees[main][ltsLock] || w.file(patchBranch, stdLock) != w.trees[stable][stdLock] {
		t.Fatal("the patch branch does not hold main's kernels")
	}
	if got := w.file(patchBranch, upgradeBaselineFile); got != "v2026.12.1\n" {
		t.Fatalf("upgrade baseline = %q, want the patched release", got)
	}

	// The candidate, then the final, then its publication, all unattended.
	w.mustPass()
	w.expect([]string{"cut 2026.12.2", "release " + patchBranch}, nil, nil)
	w.idle()
	w.finishRelease(patchBranch, "success")
	w.mustPass()
	w.expect([]string{"cut 2026.12.2", "release " + patchBranch, "release " + patchBranch}, nil, nil)
	w.idle()
	w.finishRelease(patchBranch, "success")

	w.mustPass()
	published := []string{"cut 2026.12.2", "release " + patchBranch, "release " + patchBranch, "publish 2026.12.2"}
	w.expect(published, nil, nil)
	w.idle()
	w.publish()

	w.mustPass()
	w.expect(published, nil, nil)
	if !slices.Contains(w.published, "v2026.12.2") {
		t.Fatalf("published %q", w.published)
	}
	w.idle()
}

func TestKernelReleaseWithCandidateBranch(t *testing.T) {
	w := newKernelWorld(t)
	w.candidate()

	// Both get the kernel; only the stable patch needs a branch cut.
	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, []string{trainBranch}, nil)
	w.finishCut("success")
	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, []string{trainBranch, patchBranch}, nil)
	w.merge(1)
	w.merge(2)

	w.mustPass()
	w.expect([]string{"cut 2026.12.2", "release " + patchBranch, "release " + trainBranch}, nil, nil)
	if got := w.file(trainBranch, upgradeBaselineFile); got != "v2026.12.1\n" {
		t.Fatalf("release branch pin = %q, want it unchanged", got)
	}
	w.finishRelease(trainBranch, "success")
	w.finishRelease(patchBranch, "success")
	w.mustPass()
	w.finishRelease(patchBranch, "success")
	w.mustPass()
	w.publish()

	// The new candidate is never promoted.
	w.mustPass()
	w.idle()
	w.expect([]string{"cut 2026.12.2", "release " + patchBranch, "release " + trainBranch, "release " + patchBranch, "publish 2026.12.2"}, nil, nil)
	for _, tag := range []string{"v2026.12.2", "v2027.1.0-rc.2"} {
		if !slices.Contains(w.published, tag) {
			t.Errorf("published %q, want %s", w.published, tag)
		}
	}
}

// A candidate cut for one kernel update must not carry other work into it.
func TestKernelReleaseLeavesChangedCandidateBranch(t *testing.T) {
	w := newKernelWorld(t)
	w.candidate()
	w.land(trainBranch, map[string]string{"fix": "yes\n"})

	w.mustPass()
	w.merge(1)
	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, nil, []string{trainIssue})
	if !strings.Contains(w.issues[0].body, "scripts/katl-release release 2027.1.0") {
		t.Errorf("report does not say how to cut the candidate:\n%s", w.issues[0].body)
	}
}

// Before its first candidate a release branch only takes the kernels.
func TestKernelReleaseUpdatesUnqualifiedBranch(t *testing.T) {
	w := newKernelWorld(t)
	w.candidate()
	delete(w.refs, "tags/v2027.1.0-rc.1")

	w.mustPass()
	w.merge(1)
	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, nil, nil)
	if w.file(trainBranch, ltsLock) != w.file("main", ltsLock) {
		t.Fatal("the release branch does not hold main's kernels")
	}
}

func TestKernelReleaseFailures(t *testing.T) {
	release := "release " + patchBranch
	for _, tc := range []struct {
		name    string
		arrange func(*kernelWorld)
		// dispatches and pulls are what exists once the failure is reported.
		dispatches, pulls []string
		title, message    string
	}{
		{
			name:       "branch cut fails",
			arrange:    func(w *kernelWorld) { w.mustPass(); w.finishCut("failure") },
			dispatches: []string{"cut 2026.12.2"},
			title:      patchIssue, message: "Cut release concluded failure",
		},
		{
			name: "backport fails CI",
			arrange: func(w *kernelWorld) {
				w.mustPass()
				w.finishCut("success")
				w.mustPass()
				w.checks[w.pulls[0].auto] = "failure"
			},
			dispatches: []string{"cut 2026.12.2"}, pulls: []string{patchBranch},
			title: patchIssue, message: "CI (release) concluded failure",
		},
		{
			name: "backport does not merge",
			arrange: func(w *kernelWorld) {
				w.mustPass()
				w.finishCut("success")
				w.mustPass()
				w.now = w.now.Add(25 * time.Hour)
			},
			dispatches: []string{"cut 2026.12.2"}, pulls: []string{patchBranch},
			title: patchIssue, message: "has not merged",
		},
		{
			name: "backport closed",
			arrange: func(w *kernelWorld) {
				w.mustPass()
				w.finishCut("success")
				w.mustPass()
				w.pulls[0].state = "closed"
			},
			dispatches: []string{"cut 2026.12.2"},
			title:      patchIssue, message: "closed without merging",
		},
		{
			name:       "candidate build fails before it records anything",
			arrange:    func(w *kernelWorld) { w.patched(); w.finishRelease(patchBranch, "failure") },
			dispatches: []string{"cut 2026.12.2", release},
			title:      patchIssue, message: "Release concluded failure",
		},
		{
			name: "release action refuses",
			arrange: func(w *kernelWorld) {
				w.patched()
				w.finishRelease(patchBranch, "failure")
				w.refused["2026.12.2"] = releasestate.Decision{Action: releasestate.Refuse, Message: "rc.1 did not qualify"}
			},
			dispatches: []string{"cut 2026.12.2", release},
			title:      patchIssue, message: "rc.1 did not qualify",
		},
		{
			name: "approval rejected",
			arrange: func(w *kernelWorld) {
				w.patched()
				w.finishRelease(patchBranch, "success")
				w.mustPass()
				w.finishRelease(patchBranch, "failure")
			},
			dispatches: []string{"cut 2026.12.2", release, release},
			title:      patchIssue, message: "Release concluded failure",
		},
		{
			name: "journey gate",
			arrange: func(w *kernelWorld) {
				w.issues = append(w.issues, &worldIssue{number: 1, title: "boot gap", state: "open", labels: []string{releaseBlockerLabel, journeyGapLabel}})
				w.patched()
			},
			dispatches: []string{"cut 2026.12.2"},
			title:      patchIssue, message: "boot gap",
		},
		{
			name: "main moved to another Fedora release",
			arrange: func(w *kernelWorld) {
				w.land("main", map[string]string{"mkosi.conf": "[Distribution]\nRelease=45\n"})
			},
			title: patchIssue, message: "Fedora 45",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKernelWorld(t)
			tc.arrange(w)

			w.mustPass()
			issues := []string{tc.title}
			if tc.name == "journey gate" {
				issues = []string{"boot gap", tc.title}
			}
			w.expect(tc.dispatches, tc.pulls, issues)
			if body := w.issues[len(w.issues)-1].body; !strings.Contains(body, tc.message) {
				t.Errorf("report lacks %q:\n%s", tc.message, body)
			}
			// Neither the failed step nor the report is repeated.
			w.idle()
			if !slices.Equal(w.published, []string{"v2026.12.1"}) && !slices.Equal(w.published, []string{"v2026.12.1", "v2026.12.2-rc.1"}) {
				t.Errorf("published %q", w.published)
			}
		})
	}
}

// A patch branch that a pass did not cut, or that holds other work, is somebody
// else's release: it takes the kernels and the stable release is reported.
func TestKernelReleasePatchNumberTaken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*kernelWorld)
	}{
		{name: "branch with other work", arrange: func(w *kernelWorld) {
			w.refs["heads/"+patchBranch] = w.commit(w.refs["tags/v2026.12.1"], map[string]string{"fix": "yes\n"})
		}},
		{name: "branch waiting for its work", arrange: func(w *kernelWorld) {
			stable := w.refs["tags/v2026.12.1"]
			w.refs["heads/"+patchBranch] = stable
			w.runs = append(w.runs, &worldRun{id: 1, workflow: "cut-release.yml", branch: "main", status: "completed", concluded: "success",
				title: "Cut release 2026.12.2 at " + stable, inputs: map[string]string{"version": "2026.12.2"}, byPerson: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKernelWorld(t)
			tc.arrange(w)
			dispatched := w.dispatches()

			w.mustPass()
			w.expect(dispatched, []string{patchBranch}, []string{patchIssue})
			if !strings.Contains(w.issues[0].body, "cannot be patched while "+patchBranch) {
				t.Errorf("report:\n%s", w.issues[0].body)
			}
			w.merge(1)
			w.mustPass()
			w.expect(dispatched, nil, []string{patchIssue})
		})
	}
}

func TestKernelReleaseSupersedes(t *testing.T) {
	w := newKernelWorld(t)
	w.mustPass()
	w.finishCut("success")
	w.mustPass()
	update := func(kernel string) {
		t.Helper()
		dispatched := w.dispatches()
		w.land("main", map[string]string{ltsLock: lockContent(t, "lts", kernel)})
		w.mustPass()
		w.expect(dispatched, []string{patchBranch}, nil)
	}

	update(nextKernel)
	// main rolls back to a kernel whose backport the pass itself closed.
	update(newKernel)
	last := len(w.pulls)
	w.merge(last)
	if w.file(patchBranch, ltsLock) != w.file("main", ltsLock) {
		t.Fatal("the patch branch does not hold main's kernel")
	}

	// The branch does not move under a running Release.
	w.mustPass()
	dispatched := w.dispatches()
	w.land("main", map[string]string{ltsLock: lockContent(t, "lts", nextKernel)})
	w.mustPass()
	w.expect(dispatched, nil, nil)

	// A newer kernel after the candidate makes a new candidate, not a final.
	w.finishRelease(patchBranch, "success")
	update(nextKernel)
	w.merge(len(w.pulls))
	w.mustPass()
	w.finishRelease(patchBranch, "success")
	if !slices.Contains(w.published, "v2026.12.2-rc.2") {
		t.Fatalf("published %q, want a second candidate", w.published)
	}
}

// main returning to the kernel a branch holds must not leave a backport to
// merge, on a patch branch or on a branch with a candidate.
func TestKernelReleaseRollback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*kernelWorld)
	}{
		{name: "patch branch", arrange: func(w *kernelWorld) {
			w.mustPass()
			w.finishCut("success")
			w.mustPass()
		}},
		{name: "candidate branch", arrange: func(w *kernelWorld) {
			w.candidate()
			w.mustPass()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKernelWorld(t)
			tc.arrange(w)
			dispatched := w.dispatches()
			w.land("main", map[string]string{ltsLock: lockContent(t, "lts", oldKernel)})

			w.mustPass()
			w.expect(dispatched, nil, nil)
			w.idle()
		})
	}
}

// The kernels on a branch with a candidate reach users only through a candidate
// that publishes, so a failure of one that a pass started is reported. A
// candidate that somebody else dispatched is theirs to follow.
func TestKernelReleaseFollowsItsCandidate(t *testing.T) {
	for _, byPerson := range []bool{false, true} {
		t.Run(fmt.Sprintf("dispatched by a person %t", byPerson), func(t *testing.T) {
			w := newKernelWorld(t)
			w.candidate()
			w.mustPass()
			w.merge(1)
			w.mustPass()
			run := w.running("release.yml", trainBranch)
			run.byPerson = byPerson
			// The run tags the candidate and then fails to qualify it.
			w.refs["tags/v2027.1.0-rc.2"] = run.head
			w.finishRelease(trainBranch, "failure")
			w.refused["2027.1.0"] = releasestate.Decision{Action: releasestate.Refuse, Message: "rc.2 did not qualify"}

			w.mustPass()
			var want []string
			if !byPerson {
				want = []string{"release: v2027.1.0 kernel release is blocked"}
			}
			if got := w.openIssues(); !slices.Equal(got, want) {
				t.Fatalf("open issues %q, want %q", got, want)
			}
		})
	}
}

// A pass that cannot read the release state reports itself, so kernel updates
// do not stop being released silently.
func TestKernelReleaseReportsFailingPasses(t *testing.T) {
	w := newKernelWorld(t)
	w.unreadable["releases?per_page=100"] = &apiError{status: 403, text: "gh: Resource not accessible (HTTP 403)"}

	for range 2 {
		if _, err := w.pass(); err == nil {
			t.Fatal("an unreadable release list passed")
		}
	}
	w.expect(nil, nil, []string{kernelFailing})

	clear(w.unreadable)
	w.mustPass()
	w.expect([]string{"cut 2026.12.2"}, nil, nil)
}

// A pass reads the check that holds a backport out of its branch.
func TestKernelReleaseWaitsForTheRequiredCheck(t *testing.T) {
	data, err := os.ReadFile("../../.github/rulesets/release-branches.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"context": "`+releaseCheck+`"`) {
		t.Errorf("release branches do not require %q", releaseCheck)
	}
}

func TestKernelReleaseRequiresWorkflowTokens(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "KATL_AUTOMATION_TOKEN"} {
		t.Setenv("GH_TOKEN", "workflow")
		t.Setenv("KATL_AUTOMATION_TOKEN", "app")
		os.Unsetenv(name)
		err := kernelReleaseCommand(context.Background(), nil, io.Discard, &reader{}, noGitHubWrite(t))
		if err == nil || !strings.Contains(err.Error(), "Kernel Release workflow") {
			t.Errorf("without %s: %v", name, err)
		}
	}
}
