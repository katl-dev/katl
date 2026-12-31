package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/queuemarker"
)

const stackFooter = `<sub>Stack created with <a href="https://github.com/github/gh-stack">GitHub Stacks CLI</a></sub>`

// stackScenario is what GitHub holds when someone asks to enqueue a pull
// request of a stack: #1, #2 on it and #3 on that, each changing its own file.
type stackScenario struct {
	// members lists the stack bottom first.
	members []int
	// queued lists the pull requests in the queue, in order.
	queued []int
	// others are open pull requests outside the stack.
	others []prResponse
	// pending lists the others that have auto-merge on.
	pending []int
	bodies  map[int]string
	// risky lists the stack members that also change a risky path.
	risky []int
	// approved maps a pull request to the head its recorded approval names,
	// empty for its current one.
	approved map[int]string
	// approvedOver maps a pull request to the base its recorded approval
	// names, where that is not the tip of the branch it is based on.
	approvedOver map[int]string
	// unmarked leaves the stack out of the snapshot's pull requests.
	unmarked bool
	// bases maps a pull request to a base branch other than the one the
	// stack gives it.
	bases map[int]string
	draft []int
	// changes and gated list the pull requests GitHub reports changes
	// requested on, and those labelled blocked/gate.
	changes, gated []int
	// moved lists the pull requests whose head has changed by the time their
	// queue entry shows.
	moved []int
	// checks holds each successive answer about the head checks, as the
	// conclusion of the required check on each pull request; the last repeats.
	// A pull request an answer leaves out has passed.
	checks []map[int]string
	// answer is the fixture merge-async is answered with.
	answer string
}

type stackResult struct {
	err    error
	output string
	calls  []string
	heads  map[int]string
	// patched maps a pull request to the update written to it.
	patched map[int]string
	// posted holds the comment bodies written, in order.
	posted []string
}

// dequeued lists the IDs of the queue entries removed, in order.
func (r stackResult) dequeued() []string {
	var ids []string
	for _, call := range r.calls {
		if _, rest, ok := strings.Cut(call, "-f id="); ok {
			ids = append(ids, strings.Fields(rest)[0])
		}
	}
	return ids
}

// movedHead stands for the head a member has after a push that follows its
// admission.
const movedHead = "cccccccccccccccccccccccccccccccccccccccc"

// merges lists the requests that add pull requests to the queue, by any route.
func (r stackResult) merges() []string {
	var merges []string
	for _, call := range r.calls {
		if strings.Contains(call, "merge_action=") || strings.HasPrefix(call, "pr merge") || strings.Contains(call, "enqueuePullRequest") {
			merges = append(merges, call)
		}
	}
	return merges
}

func runStackEnqueue(t *testing.T, number int, autopilotHead, allowPending bool, setup func(planFixture, *stackScenario)) stackResult {
	t.Helper()
	f := newPlanFixture(t)
	s := stackScenario{members: []int{1, 2, 3}, answer: "merge-pending.202.json",
		bodies: map[int]string{}, approved: map[int]string{}, approvedOver: map[int]string{}, bases: map[int]string{}}
	heads := map[int]string{}
	// setup runs first for the choices the commits depend on.
	if setup != nil {
		setup(f, &s)
	}

	below := f.base
	var prs []prResponse
	for i, file := range []string{"a", "b", "c"} {
		n := i + 1
		files := map[string]string{file: fmt.Sprintf("change %d\n", n)}
		if slices.Contains(s.risky, n) {
			files[".github/workflows/ci.yml"] = "policy\n"
		}
		below = f.repo.commit(below, files)
		heads[n] = below
		pr := stackPR(n, below)
		pr.Body = s.bodies[n]
		if slices.Contains(s.changes, n) {
			pr.ReviewDecision = "CHANGES_REQUESTED"
		}
		if slices.Contains(s.gated, n) {
			pr.Labels.Nodes = append(pr.Labels.Nodes, struct {
				Name string `json:"name"`
			}{blockedGate})
		}
		prs = append(prs, pr)
	}
	prs = slices.DeleteFunc(prs, func(pr prResponse) bool { return !slices.Contains(s.members, pr.Number) })
	for _, pr := range s.others {
		if slices.Contains(s.pending, pr.Number) {
			pr.AutoMergeRequest = &struct {
				EnabledAt time.Time `json:"enabledAt"`
			}{epoch}
		}
		prs = append(prs, pr)
	}
	snap := queueSnapshot{Branch: "main", BaseOid: f.base, PRs: prs}
	for _, n := range s.queued {
		addQueueEntry(&snap, snap.PRs[slices.IndexFunc(snap.PRs, func(pr prResponse) bool { return pr.Number == n })])
	}
	native := nativeStackFile(t, snap, s.members...)
	for i := range snap.PRs {
		pr := &snap.PRs[i]
		if s.unmarked {
			pr.Stack = nil
		}
		if base, ok := s.bases[pr.Number]; ok {
			pr.BaseRefName = base
		}
		pr.IsDraft = slices.Contains(s.draft, pr.Number)
	}

	dir := t.TempDir()
	var arms strings.Builder
	fmt.Fprintf(&arms, "  *'defaultBranchRef'*) cat '%s' ;;\n", snapshotFile(t, snap))
	fmt.Fprintf(&arms, "  *'stacks?pull_request='*) cat '%s' ;;\n", native)

	// After the merge request each member has a queue entry.
	position := len(snap.Entries)
	for _, n := range s.members {
		i := slices.IndexFunc(snap.PRs, func(pr prResponse) bool { return pr.Number == n })
		if i < 0 || slices.Contains(s.queued, n) {
			continue
		}
		joined := queueSnapshot{PRs: []prResponse{snap.PRs[i]}, Entries: make([]queueEntry, position)}
		addQueueEntry(&joined, joined.PRs[0])
		if slices.Contains(s.moved, n) {
			joined.PRs[0].HeadRefOid = movedHead
		}
		position++
		fmt.Fprintf(&arms, "  *'pr%d: pullRequest(number: %d) { ...watched'*) cat '%s' ;;\n", n, n,
			stackResponse(t, map[string]any{fmt.Sprintf("pr%d", n): joined.PRs[0]}))
	}

	if len(s.checks) == 0 {
		s.checks = []map[int]string{{}}
	}
	for i, conclusions := range s.checks {
		repository := map[string]any{}
		for _, n := range s.members {
			conclusion, ok := conclusions[n]
			if !ok {
				conclusion = "SUCCESS"
			}
			contexts := []checkContext{{Type: "CheckRun", Name: "CI", Conclusion: conclusion, IsRequired: true}}
			if conclusion == "MOVED" {
				repository[fmt.Sprintf("pr%d", n)] = commitChecks(f.base, nil)
				continue
			}
			repository[fmt.Sprintf("pr%d", n)] = commitChecks(heads[n], contexts)
		}
		data, err := os.ReadFile(stackResponse(t, repository))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("checks-%d", i)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Fprintf(&arms, `  *'{ commits: commits'*)
    n=0; [ -f '%[1]s/asked' ] && n=$(cat '%[1]s/asked')
    echo $((n+1)) >'%[1]s/asked'
    [ "$n" -ge %[2]d ] && n=$((%[2]d-1))
    cat '%[1]s/checks-'$n ;;
`, dir, len(s.checks))

	fixtures, err := filepath.Abs("testdata/stack")
	if err != nil {
		t.Fatal(err)
	}
	// gh exits nonzero for an HTTP error and still prints its body.
	status := 0
	if strings.HasSuffix(s.answer, ".400.json") {
		status = 1
	}
	final := "status-enqueued.200.json"
	if s.answer == "status-failed-checks.200.json" {
		s.answer, final = "merge-pending.202.json", s.answer
	}
	fmt.Fprintf(&arms, "  *'merge_action='*) cat '%s/%s'; exit %d ;;\n", fixtures, s.answer, status)
	fmt.Fprintf(&arms, "  *'/merge-async/'*) cat '%s/%s' ;;\n", fixtures, final)
	fmt.Fprintf(&arms, "  *'--method PATCH repos/katl-dev/katl/pulls/'*) n=${4##*/}; cat >'%s/patched-'$n; echo '{}' ;;\n", dir)
	for n, head := range s.approved {
		if head == "" {
			head = heads[n]
		}
		base := s.approvedOver[n]
		if base == "" {
			base = f.base
			if i := slices.Index(s.members, n); i > 0 {
				base = heads[s.members[i-1]]
			}
		}
		mark := queuemarker.Marker{Kind: "review", Value: "approved:" + head + ":" + base}
		fmt.Fprintf(&arms, "  *'/issues/%d/comments?'*) printf '%%s\\n' '[[{\"id\":1,\"body\":%q,\"author_association\":\"MEMBER\"}]]' ;;\n", n, mark.String())
	}
	arms.WriteString("  *'/comments?'*) echo '[]' ;;\n")
	fmt.Fprintf(&arms, "  *'--method POST'*) cat >>'%s/posted' ;;\n", dir)
	arms.WriteString("  *'mutation($id: ID!)'*) echo '{}' ;;\n")

	stackCheckout(t, f.repo)
	calls := fakeGHCases(t, arms.String())
	g := newGH()
	g.readDelay = time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	head := ""
	if autopilotHead {
		head = heads[number]
	}
	var out bytes.Buffer
	result := stackResult{heads: heads, patched: map[int]string{}}
	result.err = enqueueAtHead(ctx, g, number, head, allowPending, &out)
	result.output, result.calls = out.String(), calls()
	if data, err := os.ReadFile(filepath.Join(dir, "posted")); err == nil {
		for decoder := json.NewDecoder(bytes.NewReader(data)); decoder.More(); {
			var comment struct {
				Body string `json:"body"`
			}
			if err := decoder.Decode(&comment); err != nil {
				t.Fatal(err)
			}
			result.posted = append(result.posted, comment.Body)
		}
	}
	for _, n := range s.members {
		if data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("patched-%d", n))); err == nil {
			result.patched[n] = string(data)
		}
	}
	return result
}

func commitChecks(head string, contexts []checkContext) map[string]any {
	return map[string]any{"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
		"oid": head, "statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": contexts}},
	}}}}}
}

func TestEnqueueStack(t *testing.T) {
	// outside is an open pull request on main that changes one file.
	outside := func(f planFixture, file string) prResponse {
		return stackPR(9, f.repo.commit(f.base, map[string]string{file: "outside\n"}))
	}
	for _, tc := range []struct {
		name      string
		number    int
		autopilot bool
		allow     bool
		setup     func(planFixture, *stackScenario)
		// merge is the number of the pull request the one merge request
		// names, or 0 when none may be made.
		merge   int
		refused bool
		failed  bool
		want    []string
		// dequeued lists the queue entries removed again, in order.
		dequeued []string
	}{
		{name: "one request on the top", number: 3, merge: 3, want: []string{"stack #57: queued #1 #2 #3 at positions 1-3"}},
		{name: "only the prefix of a middle pull request", number: 2, merge: 2, want: []string{"stack #57: queued #1 #2 at positions 1-2"}},
		{name: "a queued bottom does not join again", number: 3, merge: 3,
			setup: func(_ planFixture, s *stackScenario) { s.queued = []int{1} },
			want:  []string{"stack #57: queued #2 #3 at positions 2-3"}},
		{name: "a queued prefix needs no request", number: 3,
			setup: func(_ planFixture, s *stackScenario) { s.queued = []int{1, 2, 3} },
			want:  []string{"stack #57: already queued #1 #2 #3 at positions 1-3"}},
		{name: "a middle conflict queues nothing", number: 3, refused: true,
			setup: func(f planFixture, s *stackScenario) {
				s.others, s.queued = []prResponse{outside(f, "b")}, []int{9}
			},
			want: []string{"refusing to enqueue stack #57: #2 conflicts with #9"}},
		{name: "a hold below refuses the whole stack", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.bodies[1] = "Change.\n\nHold: after the migration" },
			want:  []string{"refusing to enqueue stack #57: #1 is held: after the migration"}},
		{name: "a hold above the prefix does not apply", number: 2, merge: 2,
			setup: func(_ planFixture, s *stackScenario) { s.bodies[3] = "Hold: not yet" }},
		{name: "a closed pull request below", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.members = []int{8, 2, 3} },
			want:  []string{"refusing to enqueue stack #57: #8 below #3 was closed without merging"}},
		{name: "a risky bottom without approval", number: 1, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky = []int{1} },
			want:  []string{"refusing to enqueue stack #57: #1 needs a recorded review approval of its head", "katl-queue review post 1 verdict.json"}},
		{name: "a risky top without approval", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky = []int{3} },
			want:  []string{"refusing to enqueue stack #57: #3 needs a recorded review approval of its head"}},
		{name: "autopilot with a risky top without approval", number: 3, autopilot: true, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky = []int{3} },
			want:  []string{"refusing to enqueue stack #57: #3 needs a recorded review approval of its head"}},
		{name: "a risky bottom with approval", number: 3, merge: 3,
			setup: func(_ planFixture, s *stackScenario) { s.risky, s.approved[1] = []int{1}, "" }},
		{name: "a risky pull request below without approval", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky = []int{2} },
			want:  []string{"refusing to enqueue stack #57: #2 needs a recorded review approval of its head"}},
		{name: "a queued risky parent without approval", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky, s.queued = []int{2}, []int{1, 2} },
			want:  []string{"refusing to enqueue stack #57: #3 waits for a recorded approval of risky parent #2"}},
		{name: "a risky pull request below with approval", number: 3, merge: 3,
			setup: func(_ planFixture, s *stackScenario) { s.risky, s.approved[2] = []int{2}, "" }},
		{name: "an approval recorded over another base", number: 3, refused: true,
			setup: func(f planFixture, s *stackScenario) {
				s.risky, s.approved[2], s.approvedOver[2] = []int{2}, "", f.base
			},
			want: []string{"refusing to enqueue stack #57: #2 needs a recorded review approval of its head", "does not cover its current change"}},
		{name: "a risky pull request below that the snapshot does not mark as stacked", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.risky, s.unmarked = []int{2}, true },
			want:  []string{"refusing to enqueue stack #57: #2 needs a recorded review approval of its head"}},
		{name: "a member based on another branch than the one below", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.bases[2] = "main" },
			want:  []string{"refusing to enqueue stack #57: #2 is based on main, not branch-1"}},
		{name: "a bottom based on another branch than the stack's", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.bases[1] = "elsewhere" },
			want:  []string{"refusing to enqueue stack #57: #1 is based on elsewhere, not main"}},
		{name: "a draft below", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.draft = []int{2} },
			want:  []string{"refusing to enqueue stack #57: #2 is a draft"}},
		{name: "autopilot with a draft below", number: 3, autopilot: true, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.draft = []int{2} },
			want:  []string{"refusing to enqueue stack #57: #2 is a draft"}},
		{name: "changes requested below", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.changes = []int{2} },
			want:  []string{"refusing to enqueue stack #57: #2 has a review that requests changes"}},
		{name: "a gate below", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.gated = []int{1} },
			want:  []string{"refusing to enqueue stack #57: #1 is labelled blocked/gate"}},
		{name: "a lower head that changes while joining", number: 3, merge: 3, refused: true,
			setup:    func(_ planFixture, s *stackScenario) { s.moved = []int{1} },
			dequeued: []string{"id-3", "id-2", "id-1"},
			want:     []string{"refusing to enqueue stack #57: #1 changed while joining the queue"}},
		{name: "a pending conflict anywhere in the prefix", number: 3, refused: true,
			setup: func(f planFixture, s *stackScenario) {
				s.others, s.pending = []prResponse{outside(f, "a")}, []int{9}
			},
			want: []string{"refusing to enqueue #1: rebase it after #9 merges"}},
		{name: "an accepted pending conflict", number: 3, allow: true, merge: 3,
			setup: func(f planFixture, s *stackScenario) {
				s.others, s.pending = []prResponse{outside(f, "a")}, []int{9}
			},
			want: []string{"enqueueing #1 anyway"}},
		{name: "a failed check", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.checks = []map[int]string{{2: "FAILURE", 1: ""}} },
			want:  []string{"refusing to enqueue stack #57: #2 failed required check CI"}},
		{name: "pending checks are waited for", number: 3, merge: 3,
			setup: func(_ planFixture, s *stackScenario) { s.checks = []map[int]string{{2: ""}, {2: ""}, {}} },
			want:  []string{"stack #57: waiting for required check CI on #2", "queued #1 #2 #3"}},
		{name: "a check that fails while waited for", number: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.checks = []map[int]string{{2: ""}, {2: "FAILURE"}} },
			want:  []string{"#2 failed required check CI"}},
		{name: "autopilot does not wait", number: 3, autopilot: true,
			setup: func(_ planFixture, s *stackScenario) { s.checks = []map[int]string{{2: ""}, {}} },
			want:  []string{"stack #57: waiting for required check CI on #2"}},
		{name: "autopilot queues passed checks", number: 3, autopilot: true, merge: 3},
		{name: "a head that moves while checks are read", number: 3, failed: true,
			setup: func(_ planFixture, s *stackScenario) { s.checks = []map[int]string{{2: "MOVED"}} },
			want:  nil},
		{name: "a refusal by GitHub", number: 3, merge: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.answer = "merge-head-modified.400.json" },
			want:  []string{"GitHub did not queue it: Pull request head branch was modified."}},
		{name: "a request that GitHub fails later", number: 3, merge: 3, refused: true,
			setup: func(_ planFixture, s *stackScenario) { s.answer = "status-failed-checks.200.json" },
			want:  []string{`GitHub did not queue it: Pull request Required status check "CI" is queued.`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runStackEnqueue(t, tc.number, tc.autopilot, tc.allow, tc.setup)

			switch {
			case tc.refused:
				if !errors.Is(r.err, errConflict) {
					t.Errorf("enqueue = %v, want a refusal; output:\n%s", r.err, r.output)
				}
			case tc.failed:
				if r.err == nil || errors.Is(r.err, errConflict) {
					t.Errorf("enqueue = %v, want an error; output:\n%s", r.err, r.output)
				}
			case r.err != nil:
				t.Errorf("enqueue = %v; output:\n%s", r.err, r.output)
			}
			var want []string
			if tc.merge != 0 {
				want = []string{fmt.Sprintf("api --method PUT repos/katl-dev/katl/pulls/%d/merge-async -f merge_action=merge_queue -f sha=%s --hostname github.com",
					tc.merge, r.heads[tc.merge])}
			}
			if got := r.merges(); !slices.Equal(got, want) {
				t.Errorf("merge requests = %q, want %q; output:\n%s", got, want, r.output)
			}
			for _, text := range tc.want {
				if !strings.Contains(r.output, text) {
					t.Errorf("output lacks %q:\n%s", text, r.output)
				}
			}
			if got := r.dequeued(); !slices.Equal(got, tc.dequeued) {
				t.Errorf("dequeued %q, want %q; output:\n%s", got, tc.dequeued, r.output)
			}
			// Autopilot tells its own dequeue from one by hand by the marker
			// naming the head that was queued.
			marked := func(body string) bool { return strings.Contains(body, dequeueMarker(movedHead).String()) }
			if len(tc.dequeued) != 0 && !slices.ContainsFunc(r.posted, marked) {
				t.Errorf("no dequeue marker for the queued head: %q", r.posted)
			}
		})
	}
}

// The queue takes the squash commit message from the body, so GitHub's stack
// footer has to be gone before the merge request.
func TestEnqueueStackRemovesFooter(t *testing.T) {
	r := runStackEnqueue(t, 3, false, false, func(_ planFixture, s *stackScenario) {
		s.bodies[1] = "Layer 1."
		s.bodies[2] = "Layer 2.\n\n---\n\n" + stackFooter
	})
	if r.err != nil {
		t.Fatalf("enqueue = %v; output:\n%s", r.err, r.output)
	}

	var update struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal([]byte(r.patched[2]), &update); err != nil || update.Body != "Layer 2." {
		t.Errorf("update of #2 = %q, want the body without its footer", r.patched[2])
	}
	if len(r.patched) != 1 {
		t.Errorf("updated %v, want only the body that had a footer", r.patched)
	}
	call := func(part string) int {
		return slices.IndexFunc(r.calls, func(c string) bool { return strings.Contains(c, part) })
	}
	if patch, merge := call("--method PATCH"), call("merge_action="); patch < 0 || patch > merge {
		t.Errorf("body written at call %d, after the merge request at %d", patch, merge)
	}
}
