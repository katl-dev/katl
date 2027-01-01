package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	releaseHead = "1111111111111111111111111111111111111111"
	releaseTip  = "2222222222222222222222222222222222222222"
	noted       = "area: fix\n\nRelease-Note: fix it"
)

// releaseScenario is what GitHub holds about #7, a batch of backports into a
// release branch.
type releaseScenario struct {
	pr prResponse
	// pages holds the commit messages of each page of the commit listing.
	pages [][]string
	// mergeCommit is set when the first commit is a merge.
	mergeCommit bool
	autoMethod  string
	mergeBase   string
}

// run answers gh as the scenario says and returns the output of the command
// and the calls that merge or change auto-merge.
func (s releaseScenario) run(t *testing.T) (out string, writes []string, err error) {
	t.Helper()
	dir := t.TempDir()
	var arms strings.Builder
	snap := queueSnapshot{Branch: "main", BaseOid: strings.Repeat("3", 40), PRs: []prResponse{s.pr}}
	fmt.Fprintf(&arms, "  *'defaultBranchRef'*) cat '%s' ;;\n", snapshotFile(t, snap))
	fmt.Fprintf(&arms, "  *'stacks?pull_request='*) echo '[]' ;;\n")
	fmt.Fprintf(&arms, "  *'pr7: pullRequest'*) cat '%s' ;;\n", stackResponse(t, map[string]any{"pr7": s.pr}))
	fmt.Fprintf(&arms, "  *'/issues/7/comments?'*) echo '[]' ;;\n")

	var auto any
	if s.autoMethod != "" {
		auto = map[string]string{"mergeMethod": s.autoMethod}
	}
	commit := 0
	for i, messages := range s.pages {
		var nodes []any
		for _, message := range messages {
			commit++
			parents := 1
			if s.mergeCommit && commit == 1 {
				parents = 2
			}
			nodes = append(nodes, map[string]any{"commit": map[string]any{
				"oid": fmt.Sprintf("c%039d", commit), "message": message, "parents": map[string]int{"totalCount": parents},
			}})
		}
		cursor := "null"
		if i > 0 {
			cursor = fmt.Sprintf(`"page%d"`, i)
		}
		page := stackResponse(t, map[string]any{"pullRequest": map[string]any{
			"headRefOid": releaseHead, "autoMergeRequest": auto,
			"commits": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": i+1 < len(s.pages), "endCursor": fmt.Sprintf("page%d", i+1)},
				"nodes":    nodes,
			},
		}})
		fmt.Fprintf(&arms, "  *'commits(first: 100, after: %s)'*) cat '%s' ;;\n", cursor, page)
	}
	fmt.Fprintf(&arms, "  *'/compare/%s...%s?'*) echo %s ;;\n", releaseTip, releaseHead, s.mergeBase)
	fmt.Fprintf(&arms, "  'pr merge '*) printf '%%s\\n' \"$*\" >>'%s' ;;\n", filepath.Join(dir, "writes"))
	fakeGHCases(t, arms.String())

	var stdout, stderr bytes.Buffer
	err = run(t.Context(), []string{"enqueue", "7"}, &stdout, &stderr)
	data, readErr := os.ReadFile(filepath.Join(dir, "writes"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	for line := range strings.Lines(string(data)) {
		writes = append(writes, strings.TrimSuffix(line, "\n"))
	}
	return stdout.String(), writes, err
}

func newReleaseScenario() releaseScenario {
	pr := stackPR(7, releaseHead)
	pr.BaseRefName = "release/2027.1.2"
	pr.BaseRef = &struct {
		Target struct {
			Oid string `json:"oid"`
		} `json:"target"`
	}{}
	pr.BaseRef.Target.Oid = releaseTip
	return releaseScenario{pr: pr, pages: [][]string{{noted}, {noted}}, mergeBase: releaseTip}
}

func TestEnqueueReleasePR(t *testing.T) {
	const rebase = "pr merge 7 --auto --rebase --match-head-commit " + releaseHead + " --repo github.com/katl-dev/katl"
	failedCheck := func(s *releaseScenario) {
		node := commitChecks(releaseHead, []checkContext{{Type: "CheckRun", Name: "CI", Conclusion: "FAILURE", IsRequired: true}})
		data, err := json.Marshal(node["commits"])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &s.pr.HeadChecks); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*releaseScenario)
		// refused is set when the command must fail without any write.
		refused bool
		writes  []string
		want    []string
	}{
		{name: "rebase auto-merge", writes: []string{rebase}, want: []string{
			"review approval is not checked",
			"it lands on release/2027.1.2 as 2 commits by rebase merge when its required checks pass",
		}},
		{
			name: "already on rebase auto-merge", setup: func(s *releaseScenario) { s.autoMethod = "REBASE" },
			want: []string{"already has rebase auto-merge enabled"},
		},
		{
			name: "on squash auto-merge", setup: func(s *releaseScenario) { s.autoMethod = "SQUASH" },
			refused: true, want: []string{"squash method", "katl-queue dequeue 7"},
		},
		{
			name: "closed", setup: func(s *releaseScenario) { s.pr.State = "CLOSED" },
			refused: true, want: []string{"#7 is closed"},
		},
		{
			name: "merged", setup: func(s *releaseScenario) { s.pr.State, s.pr.Merged = "MERGED", true },
			refused: true, want: []string{"#7 is merged"},
		},
		{
			name: "draft", setup: func(s *releaseScenario) { s.pr.IsDraft = true },
			refused: true, want: []string{"is a draft"},
		},
		{
			name: "held", setup: func(s *releaseScenario) { s.pr.Body = "Hold: after the cut" },
			refused: true, want: []string{"is held: after the cut"},
		},
		{name: "gated", setup: func(s *releaseScenario) {
			s.pr.Labels.Nodes = append(s.pr.Labels.Nodes, struct {
				Name string `json:"name"`
			}{blockedGate})
		}, refused: true, want: []string{"is labelled blocked/gate"}},
		{
			name: "changes requested", setup: func(s *releaseScenario) { s.pr.ReviewDecision = "CHANGES_REQUESTED" },
			refused: true, want: []string{"requests changes"},
		},
		{name: "failed required check", setup: failedCheck, refused: true, want: []string{"has failed checks"}},
		{
			name: "merge commit", setup: func(s *releaseScenario) { s.mergeCommit = true },
			refused: true, want: []string{"c00000000000 area: fix: is a merge commit"},
		},
		{name: "no trailer on the second page", setup: func(s *releaseScenario) {
			s.pages[1] = []string{"area: quiet\n\nRelease-Note-Key: kernel"}
		}, refused: true, want: []string{"area: quiet: has no Release-Note: trailer"}},
		{
			name: "behind the base", setup: func(s *releaseScenario) { s.mergeBase = strings.Repeat("4", 40) },
			refused: true, want: []string{"rebase it onto origin/release/2027.1.2 and push with --force-with-lease"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newReleaseScenario()
			if tc.setup != nil {
				tc.setup(&s)
			}

			out, writes, err := s.run(t)

			if tc.refused && !errors.Is(err, errConflict) || !tc.refused && err != nil {
				t.Fatalf("enqueue = %v; output:\n%s", err, out)
			}
			if !slices.Equal(writes, tc.writes) {
				t.Errorf("writes = %q, want %q; output:\n%s", writes, tc.writes, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

// A head marks autopilot, which leaves release branches alone.
func TestEnqueueAtHeadLeavesReleasePR(t *testing.T) {
	s := newReleaseScenario()
	calls := fakeGHCases(t, fmt.Sprintf(`  *'stacks?pull_request='*) echo '[]' ;;
  *'pr7: pullRequest'*) cat '%s' ;;`, stackResponse(t, map[string]any{"pr7": s.pr})))

	var out bytes.Buffer
	err := enqueueAtHead(t.Context(), newGH(), 7, releaseHead, false, &out)

	if err == nil || !strings.Contains(err.Error(), "only an enqueue by hand") {
		t.Errorf("enqueue = %v, want a refusal", err)
	}
	if slices.ContainsFunc(calls(), func(call string) bool { return strings.HasPrefix(call, "pr merge") }) {
		t.Errorf("merged: %q", calls())
	}
}

func TestEnqueueMainPRSquashes(t *testing.T) {
	f := newPlanFixture(t)
	pr := stackPR(7, f.repo.commit(f.base, map[string]string{"a": "change\n"}))
	queued := pr
	queued.MergeQueueEntry = &prQueueEntry{Position: 1, State: "QUEUED"}
	merged := filepath.Join(t.TempDir(), "merged")
	stackCheckout(t, f.repo)
	calls := fakeGHCases(t, fmt.Sprintf(`  *'defaultBranchRef'*) cat '%s' ;;
  *'stacks?pull_request='*) echo '[]' ;;
  *'pr7: pullRequest'*) if [ -f '%s' ]; then cat '%s'; else cat '%s'; fi ;;
  *'/issues/7/comments?'*) echo '[]' ;;
  'pr merge '*) : >'%[2]s' ;;`,
		snapshotFile(t, queueSnapshot{Branch: "main", BaseOid: f.base, PRs: []prResponse{pr}}), merged,
		stackResponse(t, map[string]any{"pr7": queued}), stackResponse(t, map[string]any{"pr7": pr})))

	var out, stderr bytes.Buffer
	if err := run(t.Context(), []string{"enqueue", "7"}, &out, &stderr); err != nil {
		t.Fatalf("enqueue = %v; output:\n%s", err, &out)
	}

	var writes []string
	for _, call := range calls() {
		if strings.HasPrefix(call, "pr merge") {
			writes = append(writes, call)
		}
	}
	want := []string{"pr merge 7 --auto --squash --match-head-commit " + pr.HeadRefOid + " --repo github.com/katl-dev/katl"}
	if !slices.Equal(writes, want) {
		t.Errorf("writes = %q, want %q", writes, want)
	}
}
