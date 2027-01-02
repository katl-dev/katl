package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// finalDispatched takes a patch of the stable release up to its dispatched
// final.
func (w *kernelWorld) finalDispatched() {
	w.t.Helper()
	w.patched()
	w.finishRelease(patchBranch, "success")
	w.mustPass()
}

var finalRuns = []string{"cut 2026.12.2", "release " + patchBranch, "release " + patchBranch}

// A release branch tagged before passes published their own finals asks for an
// approval that nobody needs to give.
func TestKernelReleasePublishesPastApprovalRequest(t *testing.T) {
	w := newKernelWorld(t)
	w.finalDispatched()
	run := w.qualifyFinal(patchBranch, "waiting", "")

	w.mustPass()
	w.expect(append(slices.Clone(finalRuns), "publish 2026.12.2"), nil, nil)
	w.idle()
	w.publish()

	w.mustPass()
	if run.concluded != "cancelled" {
		t.Errorf("approval request is %s %s, want it cancelled", run.status, run.concluded)
	}
	w.expect(append(slices.Clone(finalRuns), "publish 2026.12.2"), nil, nil)
	w.idle()
}

// Publication without approval takes a pass's own release with nothing but
// main's kernels. The pass does not ask for anything else, and the publication
// job refuses it by itself.
func TestKernelReleaseKeepsApproval(t *testing.T) {
	for _, tc := range []struct {
		name string
		// branch changes what the final is built from, before its candidate.
		branch func(*kernelWorld)
		final  func(*kernelWorld)
		want   string
		// report is what the pass says in place of building the final again.
		report string
	}{
		{
			name: "final started by hand",
			final: func(w *kernelWorld) {
				w.running("release.yml", patchBranch).byPerson = true
				w.qualifyFinal(patchBranch, "waiting", "")
			},
			want: "no run that Kernel Release started",
		},
		{
			name:  "approval rejected",
			final: func(w *kernelWorld) { w.qualifyFinal(patchBranch, "completed", "failure") },
			want:  "no run that Kernel Release started",
		},
		{
			name:  "nothing qualified",
			final: func(w *kernelWorld) { w.running("release.yml", patchBranch).status = "waiting" },
			want:  "no run that Kernel Release started",
		},
		{
			name: "branch cut by hand",
			final: func(w *kernelWorld) {
				w.runs[0].byPerson = true
				w.qualifyFinal(patchBranch, "completed", "success")
			},
			want: "was not cut by Kernel Release",
		},
		{
			name: "other work on the branch",
			final: func(w *kernelWorld) {
				w.qualifyFinal(patchBranch, "completed", "success")
				w.land(patchBranch, map[string]string{"fix": "yes\n"})
			},
			want: "holds more than kernel updates",
		},
		{
			name: "lock that main does not hold",
			branch: func(w *kernelWorld) {
				w.land(patchBranch, map[string]string{ltsLock: w.file("main", ltsLock) + "\n"})
			},
			want:   "no run that Kernel Release started",
			report: "qualified and is not published automatically",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKernelWorld(t)
			if tc.branch == nil {
				w.finalDispatched()
				tc.final(w)
			} else {
				w.patched()
				tc.branch(w)
				// The head moved, so the candidate is built again.
				w.finishRelease(patchBranch, "success")
				w.mustPass()
				w.finishRelease(patchBranch, "success")
				w.mustPass()
				w.finishRelease(patchBranch, "success")
			}

			before := w.dispatches()
			w.mustPass()
			if got := w.dispatches(); !slices.Equal(got, before) {
				t.Errorf("dispatched %q, want %q and no publication", got, before)
			}
			if tc.report != "" && (len(w.issues) != 1 || !strings.Contains(w.issues[0].body, tc.report)) {
				t.Errorf("open issues %q, want a report with %q", w.openIssues(), tc.report)
			}
			if _, err := w.confirm("2026.12.2"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("publication job = %v, want a refusal with %q", err, tc.want)
			}
		})
	}
}

func TestKernelReleaseWithdrawsSupersededApproval(t *testing.T) {
	w := newKernelWorld(t)
	w.finalDispatched()
	run := w.qualifyFinal(patchBranch, "waiting", "")
	w.land("main", map[string]string{ltsLock: lockContent(t, "lts", nextKernel)})

	w.mustPass()
	if run.concluded != "cancelled" {
		t.Fatalf("approval request is %s %s, want it cancelled", run.status, run.concluded)
	}
	w.mustPass()
	w.expect(finalRuns, []string{patchBranch}, nil)
}

// The branch takes a newer kernel only after the version that is being
// published exists.
func TestKernelReleaseHoldsBranchWhilePublishing(t *testing.T) {
	w := newKernelWorld(t)
	w.finalDispatched()
	w.finishRelease(patchBranch, "success")
	w.mustPass()
	w.land("main", map[string]string{ltsLock: lockContent(t, "lts", nextKernel)})

	w.mustPass()
	w.expect(append(slices.Clone(finalRuns), "publish 2026.12.2"), nil, nil)
}

func TestKernelReleaseReportsFailedPublication(t *testing.T) {
	w := newKernelWorld(t)
	w.publishers = []string{"main", "release/[0-9]*"}
	w.finalDispatched()
	w.finishRelease(patchBranch, "success")
	w.mustPass()
	// A repository that has not been set up publishes nothing.
	if _, err := w.confirm("2026.12.2"); err == nil || !strings.Contains(err.Error(), "must allow only the main branch") {
		t.Fatalf("publication job = %v, want a refusal", err)
	}
	run := w.running("release.yml", "main")
	run.status, run.concluded = "completed", "failure"

	w.mustPass()
	published := append(slices.Clone(finalRuns), "publish 2026.12.2")
	w.expect(published, nil, []string{patchIssue})
	if !strings.Contains(w.issues[0].body, "re-run its failed jobs: "+runURL(run.id)) {
		t.Errorf("report does not say what to re-run:\n%s", w.issues[0].body)
	}
	w.idle()
}

// The command reads the release decision itself and states what to publish.
func TestConfirmKernelRelease(t *testing.T) {
	const version = "2026.12.1"
	source, main := strings.Repeat("2", 40), strings.Repeat("3", 40)
	endpoints := repoPrefix + "environments/release-kernel"
	files := repoPrefix + "compare/" + source + "..." + readerHead + "?per_page=1"
	runs := repoPrefix + "actions/workflows/release.yml/runs?branch=release%2F2026.12.1&event=workflow_dispatch&per_page=100"
	for _, tc := range []struct {
		name   string
		change func(*fakeGitHub, map[string]any)
		want   string
	}{
		{name: "pass's own kernel patch"},
		{name: "environment does not exist", want: "read the release-kernel environment",
			change: func(f *fakeGitHub, _ map[string]any) { f.responses[endpoints] = &apiError{status: 404} }},
		{name: "environment takes any branch", want: "must allow only the main branch",
			change: func(f *fakeGitHub, _ map[string]any) { f.responses[endpoints] = map[string]any{} }},
		{name: "not the next patch", want: "is not the next patch",
			change: func(f *fakeGitHub, _ map[string]any) {
				f.pages[repoPrefix+"releases?per_page=100"] = []any{[]any{map[string]any{"tag_name": "v2026.11.0"}}}
				f.pages[repoPrefix+"git/matching-refs/tags/v2026.11.0?per_page=100"] = refPage("refs/tags/v2026.11.0", source)
			}},
		{name: "other file", want: "holds more than kernel updates",
			change: func(f *fakeGitHub, _ map[string]any) {
				f.responses[files] = map[string]any{"status": "ahead", "files": []any{map[string]any{"filename": "cmd/katlc/main.go"}}}
			}},
		{name: "gate that no attempt passed", want: "no successful release unit tests",
			change: func(f *fakeGitHub, _ map[string]any) {
				for _, run := range []int64{7, 8} {
					jobs := omitReleaseJob(releaseCommitJobs(run), releaseUnitJob)
					setReleaseCommitJobs(f, run, jobs, len(jobs))
				}
			}},
		{name: "final started by hand", want: "no run that Kernel Release started",
			change: func(_ *fakeGitHub, final map[string]any) {
				final["actor"] = map[string]any{"login": "maintainer", "type": "User", "id": 1}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, attestation := finalWorld(t)
			f.pages[repoPrefix+"releases?per_page=100"] = []any{append(f.pages[repoPrefix+"releases?per_page=100"][0].([]any),
				map[string]any{"tag_name": "v2026.12.0"})}
			f.pages[repoPrefix+"git/matching-refs/tags/v2026.12.0?per_page=100"] = refPage("refs/tags/v2026.12.0", source)
			f.pages[repoPrefix+"git/matching-refs/heads/main?per_page=100"] = refPage("refs/heads/main", main)
			for path, content := range map[string]string{
				"mkosi.conf":        "[Distribution]\nDistribution=fedora\nRelease=44\n",
				upgradeBaselineFile: "v2026.12.0\n",
				ltsLock:             lockContent(t, "lts", newKernel),
				stdLock:             lockContent(t, "standard", standard),
			} {
				f.raw[repoPrefix+"contents/"+path+"?ref="+readerHead] = []byte(content)
			}
			f.responses[files] = map[string]any{"status": "ahead", "files": []any{
				map[string]any{"filename": upgradeBaselineFile}, map[string]any{"filename": releaseVersionFile}}}

			bot := map[string]any{"login": "github-actions[bot]", "type": "Bot", "id": 41898282}
			cut := runAttempt(4, 1, main, "2026-12-01T00:00:00Z")
			cut["head_branch"], cut["path"], cut["conclusion"] = "main", ".github/workflows/cut-release.yml", "success"
			cut["display_title"], cut["actor"] = "Cut release "+version+" at "+source, bot
			f.pages[repoPrefix+"actions/workflows/cut-release.yml/runs?branch=main&event=workflow_dispatch&per_page=100"] = []any{
				map[string]any{"workflow_runs": []any{cut}}}
			// A release branch older than this job asks for approval, and the run
			// that does must not count against its own publication.
			final := runAttempt(8, 1, readerHead, "2026-12-01T02:00:00Z")
			final["status"], final["conclusion"], final["actor"] = "waiting", "", bot
			f.pages[runs] = []any{map[string]any{"workflow_runs": []any{final}}}
			f.pages[runsQuery("waiting")] = []any{map[string]any{"workflow_runs": []any{final}}}
			f.pages[runsQuery("in_progress")] = []any{map[string]any{"workflow_runs": []any{}}}
			setReleaseCommitJobs(f, 7, releaseCommitJobs(7), len(releaseCommitJobs(7)))
			setReleaseCommitJobs(f, 8, releaseCommitJobs(8), len(releaseCommitJobs(8)))
			f.responses[endpoints] = map[string]any{"deployment_branch_policy": map[string]any{"custom_branch_policies": true}}
			f.responses[endpoints+"/deployment-branch-policies?per_page=100"] = map[string]any{
				"branch_policies": []any{map[string]any{"name": "main", "type": "branch"}}}
			if tc.change != nil {
				tc.change(f, final)
			}

			r := newTestReader(f)
			r.provenance = &provenance{call: attestation.call, repository: repository}
			call := func(name string, args ...string) ([]byte, error) {
				if name != "env" || len(args) != 2 || args[1] != "scripts/fedora-release" {
					return nil, fmt.Errorf("unexpected command %s %q", name, args)
				}
				return exec.Command("env", args[0], "../../scripts/fedora-release").Output()
			}
			var out bytes.Buffer
			err := confirmKernelRelease(context.Background(), []string{version, readerHead}, &out, r, call)
			requireReleaseError(t, err, tc.want)
			want := ""
			if tc.want == "" {
				want = "DIGEST=" + finalFixtureDigest + "\nBUILD_RUN=8\n"
			}
			if out.String() != want {
				t.Errorf("output = %q, want %q", out.String(), want)
			}
		})
	}
}

func refPage(name, commit string) []any {
	return []any{[]any{map[string]any{"ref": name, "object": map[string]any{"sha": commit, "type": "commit"}}}}
}
