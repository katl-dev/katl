package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/queuemarker"
)

func reviewComments(verdict, head, base string) string {
	mark := queuemarker.Marker{Kind: "review", Value: verdict + ":" + head + ":" + base}
	return fmt.Sprintf(`[[{"id":1,"body":%q,"author_association":"MEMBER"}]]`, mark.String())
}

// A pull request outside a stack joins the queue only with a recorded approval
// where its paths require one, and only from a state that allows it.
func TestEnqueueRequiresOwnApproval(t *testing.T) {
	const (
		policy = ".github/workflows/ci.yml"
		lock   = "kernels/fedora-44/x86_64/standard.json"
	)
	refusal := "#4 needs a recorded review approval of its head"
	for _, tc := range []struct {
		name string
		// file is the one the pull request changes.
		file string
		// verdict is recorded of reviewed: the head, the same change before
		// it was rebased, or an earlier, different change.
		verdict, reviewed string
		// bot opened the pull request, where a person did not.
		bot, branch       string
		queued, autopilot bool
		body, label       string
		draft             bool
		// refused lists what a refusal says, if one is due.
		refused []string
	}{
		{name: "no record", file: policy,
			refused: []string{refusal, "none is recorded", "katl-queue review post 4 verdict.json"}},
		{name: "no record, from autopilot", file: policy, autopilot: true,
			refused: []string{refusal, "none is recorded"}},
		{name: "approval of the head", file: policy, verdict: "approved", reviewed: "head"},
		{name: "approval of the change before a rebase", file: policy, verdict: "approved", reviewed: "original"},
		{name: "approval of an earlier change", file: policy, verdict: "approved", reviewed: "earlier",
			refused: []string{refusal, "does not cover its current change"}},
		{name: "changes requested", file: policy, verdict: "changes-requested", reviewed: "head",
			refused: []string{refusal, "requests changes"}},
		{name: "paths that need no review", file: "a"},
		{name: "automation", file: lock, bot: "katl-bot", branch: "automation/kernels-fedora"},
		{name: "a person on an automation branch", file: lock, branch: "automation/kernels-fedora",
			refused: []string{refusal}},
		{name: "automation outside its paths", file: policy, bot: "katl-bot", branch: "automation/kernels-fedora",
			refused: []string{refusal}},
		{name: "already queued", file: policy, queued: true},
		{name: "changes requested where no review is needed", file: "a", verdict: "changes-requested", reviewed: "head",
			refused: []string{"#4 has a review that requests changes"}},
		{name: "held", file: "a", body: "Hold: after #3", refused: []string{"#4 is held: after #3"}},
		{name: "draft", file: "a", draft: true, refused: []string{"#4 is a draft"}},
		{name: "gated", file: "a", label: blockedGate, refused: []string{"#4 is labelled blocked/gate"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFixture(t)
			change := map[string]string{tc.file: "change\n"}
			main := f.repo.commit(f.base, map[string]string{"b": "ahead\n"})
			head := f.repo.commit(main, change)
			pr := stackPR(4, head)
			if tc.branch != "" {
				pr.HeadRefName = tc.branch
			}
			pr.Author = &struct {
				Login    string `json:"login"`
				Typename string `json:"__typename"`
			}{"someone", "User"}
			if tc.bot != "" {
				pr.Author.Login, pr.Author.Typename = tc.bot, "Bot"
			}
			pr.Body, pr.IsDraft = tc.body, tc.draft
			if tc.label != "" {
				pr.Labels.Nodes = append(pr.Labels.Nodes, struct {
					Name string `json:"name"`
				}{tc.label})
			}
			comments := "[]"
			if tc.reviewed != "" {
				reviewed := map[string][2]string{
					"head":     {head, main},
					"original": {f.repo.commit(f.base, change), f.base},
					"earlier":  {f.repo.commit(f.base, map[string]string{tc.file: "earlier\n"}), f.base},
				}[tc.reviewed]
				comments = reviewComments(tc.verdict, reviewed[0], reviewed[1])
			}

			snap := queueSnapshot{Branch: "main", BaseOid: main, PRs: []prResponse{pr}}
			joined := queueSnapshot{PRs: []prResponse{pr}}
			addQueueEntry(&joined, pr)
			if tc.queued {
				addQueueEntry(&snap, pr)
			}
			before := stackResponse(t, map[string]any{"pr4": snap.PRs[0]})
			after := stackResponse(t, map[string]any{"pr4": joined.PRs[0]})
			enabled := filepath.Join(t.TempDir(), "enabled")
			stackCheckout(t, f.repo)
			calls := fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'stacks?pull_request='*) echo '[]' ;;
  *'pr4: pullRequest(number: 4) { ...watched'*) if [ -f '%[4]s' ]; then cat '%[3]s'; else cat '%[2]s'; fi ;;
  'pr merge'*) : >'%[4]s' ;;
  *'/issues/4/comments?'*) printf '%%s\n' '%[5]s' ;;`,
				snapshotFile(t, snap), before, after, enabled, comments))
			g := newGH()
			g.readDelay = time.Millisecond
			expected := ""
			if tc.autopilot {
				expected = head
			}

			var out bytes.Buffer
			err := enqueueAtHead(t.Context(), g, 4, expected, false, &out)

			if len(tc.refused) != 0 {
				if !errors.Is(err, errConflict) {
					t.Errorf("enqueue = %v, want a refusal; output:\n%s", err, &out)
				}
			} else if err != nil {
				t.Errorf("enqueue = %v; output:\n%s", err, &out)
			}
			for _, text := range tc.refused {
				if !strings.Contains(out.String(), text) {
					t.Errorf("output lacks %q:\n%s", text, &out)
				}
			}
			merges := slices.DeleteFunc(calls(), func(c string) bool { return !strings.HasPrefix(c, "pr merge") })
			var want []string
			if len(tc.refused) == 0 && !tc.queued {
				want = []string{"pr merge 4 --auto --squash --match-head-commit " + head + " --repo github.com/katl-dev/katl"}
			}
			if !slices.Equal(merges, want) {
				t.Errorf("merge requests = %q, want %q; output:\n%s", merges, want, &out)
			}
		})
	}
}

// Autopilot does not plan an enqueue that admission would refuse, and leaves
// auto-merge a person turned on alone.
func TestAutopilotHoldsUnapproved(t *testing.T) {
	const policy = ".github/workflows/"
	f := newPlanFixture(t)
	base := f.repo.commit(f.base, map[string]string{policy + "one.yml": "policy\n"})
	f.repo.git("mv", policy+"one.yml", "one.yml")
	f.repo.git("commit", "--quiet", "-m", "move workflow out of GitHub configuration")
	renamed := f.repo.git("rev-parse", "HEAD")
	var prs []prResponse
	checks := map[string]any{}
	for i, file := range []string{"one.yml", "two.yml", "three.yml"} {
		n := i + 1
		head := renamed
		if n != 1 {
			head = f.repo.commit(base, map[string]string{policy + file: "policy\n"})
		}
		pr := stackPR(n, head)
		prs = append(prs, pr)
		checks[fmt.Sprintf("pr%d", n)] = commitChecks(pr.HeadRefOid, nil)
	}
	prs[2].AutoMergeRequest = &struct {
		EnabledAt time.Time `json:"enabledAt"`
	}{epoch}
	snap := queueSnapshot{Branch: "main", BaseOid: base, PRs: prs}
	stackCheckout(t, f.repo)
	fakeGHCases(t, fmt.Sprintf(`
  *'defaultBranchRef'*) cat '%s' ;;
  *'{ commits: commits'*) cat '%s' ;;
  *'/issues/2/comments?'*) printf '%%s\n' '%s' ;;
  *'/comments?'*) echo '[]' ;;
  *'/files?'*) echo '[[{"filename":"one.yml","previous_filename":".github/workflows/one.yml"}]]' ;;
  *'/dependencies/blocked_by'*) ;;`,
		snapshotFile(t, snap), stackResponse(t, checks),
		reviewComments("approved", prs[1].HeadRefOid, base)))

	_, d, err := readDecision(t.Context(), newGH(), "")
	if err != nil {
		t.Fatal(err)
	}

	if got, want := actionSummary(d), []string{"enqueue #2"}; !slices.Equal(got, want) {
		t.Errorf("actions = %q, want %q", got, want)
	}
	if len(d.Plan.Held) != 1 || d.Plan.Held[0].Number != 1 || !strings.Contains(d.Plan.Held[0].Reason, "katl-queue review post 1 verdict.json") {
		t.Errorf("held = %+v, want #1 for want of an approval", d.Plan.Held)
	}
	labels := map[int]string{}
	for _, a := range d.Actions {
		if a.Kind == actionLabel {
			labels[a.Number] = a.Labels.Add
		}
	}
	if want := map[int]string{1: blockedReview, 2: labelAutomerge, 3: labelAutomerge}; !maps.Equal(labels, want) {
		t.Errorf("labels = %v, want %v", labels, want)
	}
}
