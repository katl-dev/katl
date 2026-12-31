package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/workstationtest"
)

// recoveryHub is a GitHub holding native stack #57: #1, #2 on it and #3 on
// that, each changing its own file. Heads are those of the branches in a real
// repository, so a push shows at once, and it keeps the comments written to it.
type recoveryHub struct {
	t *testing.T
	f planFixture
	// dir holds what the fake gh answers with.
	dir string
	// squash is main after #1 has merged and another change has followed.
	squash string
	calls  func() []string
	// retargetWait is watch's bound on the wait for a retarget.
	retargetWait time.Duration
}

// scene is what GitHub shows at one time.
type scene struct {
	main string
	// limit is the queue's build limit, 0 when GitHub gives none.
	limit  int
	merged []int
	queued []int
	// removed maps a pull request to the reason of its latest removal from
	// the queue, and round tells one removal from a later one.
	removed map[int]string
	round   int
	// unretargeted keeps #2 based on the branch of the merged #1.
	unretargeted bool
}

func newRecoveryHub(t *testing.T) *recoveryHub {
	t.Helper()
	f := newPlanFixture(t)
	below := f.base
	for i, file := range []string{"a", "b", "c"} {
		below = f.repo.commit(below, map[string]string{file: fmt.Sprintf("change %d\n", i+1)})
		f.repo.git("branch", fmt.Sprintf("branch-%d", i+1), below)
	}
	squash := f.repo.commit(f.base, map[string]string{"a": "change 1\n"})
	h := &recoveryHub{t: t, f: f, dir: t.TempDir(), squash: f.repo.commit(squash, map[string]string{"d": "later\n"})}

	render := "#!" + workstationtest.Tool(t, "sh") + "\nexec sed"
	for n := 1; n <= 3; n++ {
		render += fmt.Sprintf(` -e "s/@H%d@/$(git -C '%s' rev-parse refs/heads/branch-%d)/g"`, n, f.repo.dir, n)
	}
	if err := os.WriteFile(h.path("render"), []byte(render+" \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixtures, err := filepath.Abs("testdata/stack")
	if err != nil {
		t.Fatal(err)
	}

	var arms strings.Builder
	arm := func(pattern, command string) {
		fmt.Fprintf(&arms, "  *%s*) %s ;;\n", pattern, strings.NewReplacer("DIR", h.dir, "REPO", f.repo.dir, "FIXTURES", fixtures, "VIEWER", viewer).Replace(command))
	}
	arm("'defaultBranchRef'", "[ -x 'DIR/on-read' ] && 'DIR/on-read'; 'DIR/render' 'DIR/snapshot'")
	arm("'stacks?pull_request='", "'DIR/render' 'DIR/stack'")
	for n := 1; n <= 3; n++ {
		arm(fmt.Sprintf("'pr%d: pullRequest(number: %d) { ...watched'", n, n),
			fmt.Sprintf("if [ -f 'DIR/joined' ]; then 'DIR/render' 'DIR/joined-%d'; else 'DIR/render' 'DIR/pr-%d'; fi", n, n))
	}
	arm("'{ commits: commits'", "'DIR/render' 'DIR/checks'")
	arm("'merge_action='", ": >'DIR/joined'; cat 'FIXTURES/merge-pending.202.json'")
	arm("'/merge-async/'", "cat 'FIXTURES/status-enqueued.200.json'")
	arm("'--method PATCH'", "cat >/dev/null; echo '{}'")
	arm("'--method POST'*'/comments'", `body=$(cat)
    [ -f 'DIR/readonly' ] && { echo 'gh: Resource not accessible (HTTP 403)' >&2; exit 1; }
    a="$*"; n=${a##*issues/}; n=${n%%/*}
    echo >>'DIR/ids'
    printf '{"id":%s,"user":{"login":"VIEWER"},%s\n' "$(wc -l <'DIR/ids')" "${body#?}" >>'DIR/comments-'$n`)
	arm("'issues/'*'/comments?'", `a="$*"; n=${a##*issues/}; n=${n%%/*}
    printf '[['; [ -f 'DIR/comments-'$n ] && paste -sd, 'DIR/comments-'$n; printf ']]\n'`)
	arm("'/compare/'", `[ -x 'DIR/on-compare' ] && 'DIR/on-compare'; a="$*"; r=${a##*compare/}; r=${r%%\?*}; git -C 'REPO' merge-base "${r%%...*}" "${r##*...}"`)

	stackCheckout(t, f.repo)
	h.calls = fakeGHCases(t, arms.String())
	return h
}

func (h *recoveryHub) path(name string) string { return filepath.Join(h.dir, name) }

func (h *recoveryHub) head(n int) string {
	return h.f.repo.git("rev-parse", fmt.Sprintf("refs/heads/branch-%d", n))
}

// pushOnRead pushes commit to the branch of a pull request just before GitHub
// answers the given later reading of the queue.
func (h *recoveryHub) pushOnRead(reading, n int, commit string) {
	h.t.Helper()
	script := fmt.Sprintf("#!%s\necho >>'%s'\n[ \"$(wc -l <'%s')\" -eq %d ] && git -C '%s' branch --force branch-%d %s\ntrue\n",
		workstationtest.Tool(h.t, "sh"), h.path("reads"), h.path("reads"), reading, h.f.repo.dir, n, commit)
	if err := os.WriteFile(h.path("on-read"), []byte(script), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// pushOnCompare pushes commit to the branch of a pull request, once, while
// watch is comparing what it read.
func (h *recoveryHub) pushOnCompare(n int, commit string) {
	h.t.Helper()
	script := fmt.Sprintf("#!%s\nrm '%s'\ngit -C '%s' branch --force branch-%d %s\n",
		workstationtest.Tool(h.t, "sh"), h.path("on-compare"), h.f.repo.dir, n, commit)
	if err := os.WriteFile(h.path("on-compare"), []byte(script), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// move points the branch of a pull request at a commit.
func (h *recoveryHub) move(n int, commit string) {
	h.f.repo.git("branch", "--force", fmt.Sprintf("branch-%d", n), commit)
}

// show makes GitHub hold the scene and returns what a poll of it reads.
func (h *recoveryHub) show(s scene) map[int]prResponse {
	t := h.t
	t.Helper()
	if err := os.Remove(h.path("joined")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	snap := queueSnapshot{Branch: "main", BaseOid: s.main, BuildLimit: s.limit}
	polled := map[int]prResponse{}
	for n := 1; n <= 3; n++ {
		if slices.Contains(s.merged, n) {
			polled[n] = prResponse{Number: n, State: "MERGED", Merged: true}
			continue
		}
		pr := stackPR(n, fmt.Sprintf("@H%d@", n))
		if reason, ok := s.removed[n]; ok {
			pr.TimelineItems.Nodes = []removalEvent{{ID: fmt.Sprintf("removal-%d-%d", n, s.round), CreatedAt: epoch.Add(time.Duration(s.round) * time.Hour), Reason: reason}}
		}
		snap.PRs = append(snap.PRs, pr)
	}
	for _, n := range s.queued {
		addQueueEntry(&snap, snap.PRs[slices.IndexFunc(snap.PRs, func(pr prResponse) bool { return pr.Number == n })])
	}
	native := nativeStackFile(t, snap, 1, 2, 3)
	if s.unretargeted {
		snap.PRs[0].BaseRefName = "branch-1"
	}
	data, err := os.ReadFile(native)
	if err != nil {
		t.Fatal(err)
	}
	var stack []map[string]any
	if err := json.Unmarshal(data, &stack); err != nil {
		t.Fatal(err)
	}
	for _, m := range stack[0]["pull_requests"].([]any) {
		member := m.(map[string]any)
		if slices.Contains(s.merged, int(member["number"].(float64))) {
			member["merged_at"] = epoch
		}
	}
	if data, err = json.Marshal(stack); err != nil {
		t.Fatal(err)
	}
	h.write("stack", data)
	h.copy("snapshot", snapshotFile(t, snap))

	checks := map[string]any{}
	for _, pr := range snap.PRs {
		alias := fmt.Sprintf("pr%d", pr.Number)
		checks[alias] = commitChecks(pr.HeadRefOid, []checkContext{{Type: "CheckRun", Name: "CI", Conclusion: "SUCCESS", IsRequired: true}})
		h.copy(fmt.Sprintf("pr-%d", pr.Number), stackResponse(t, map[string]any{alias: pr}))
		joined := queueSnapshot{PRs: []prResponse{pr}, Entries: make([]queueEntry, pr.Number)}
		addQueueEntry(&joined, pr)
		h.copy(fmt.Sprintf("joined-%d", pr.Number), stackResponse(t, map[string]any{alias: joined.PRs[0]}))

		current := pr
		current.HeadRefOid = h.head(pr.Number)
		polled[pr.Number] = current
	}
	h.copy("checks", stackResponse(t, checks))
	return polled
}

func (h *recoveryHub) write(name string, data []byte) {
	h.t.Helper()
	if err := os.WriteFile(h.path(name), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *recoveryHub) copy(name, from string) {
	h.t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(name, data)
}

func (h *recoveryHub) client() *gh {
	g := newGH()
	g.readDelay = time.Millisecond
	return g
}

// enqueue queues the whole stack as katl-queue enqueue does.
func (h *recoveryHub) enqueue() (error, string) {
	h.t.Helper()
	h.show(scene{main: h.f.base})
	var out bytes.Buffer
	err := enqueueAtHead(h.t.Context(), h.client(), 3, "", false, &out)
	return err, out.String()
}

// watch runs katl-queue watch on #3 with a new process, showing one scene to
// each poll in turn.
func (h *recoveryHub) watch(remote string, scenes ...scene) (error, string) {
	t := h.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	stacks := &stackWatch{g: h.client(), rebaser: rebaser{local: ".", remote: remote, env: os.Environ()}, out: &out, errOut: &errOut, retargetWait: h.retargetWait}
	h.show(scenes[0])
	next := 0
	poll := func(_ context.Context, numbers []int) (map[int]prResponse, error) {
		if next == len(scenes) {
			cancel()
			return nil, errors.New("watch polled past the last scene")
		}
		prs := h.show(scenes[next])
		next++
		maps.DeleteFunc(prs, func(n int, _ prResponse) bool { return !slices.Contains(numbers, n) })
		return prs, nil
	}
	err := follow(ctx, []int{3}, poll, nil, stacks, time.Millisecond, &out, &errOut)
	return err, out.String() + errOut.String()
}

// merges lists the heads the merge requests named, in order.
func (h *recoveryHub) merges() []string {
	var heads []string
	for _, call := range h.calls() {
		if _, rest, ok := strings.Cut(call, "-f sha="); ok {
			heads = append(heads, strings.Fields(rest)[0])
		}
	}
	return heads
}

func (h *recoveryHub) scenes() (queued, ejected, requeued, landed scene) {
	removed := map[int]string{2: removalMergeConflict, 3: removalStackInvalidated}
	queued = scene{main: h.f.base, queued: []int{1, 2, 3}}
	// #2 is as deep as the queue builds, so its conflict is not the limit's.
	ejected = scene{main: h.squash, limit: 2, merged: []int{1}, removed: removed, round: 1}
	requeued = scene{main: h.squash, merged: []int{1}, queued: []int{2, 3}, removed: removed, round: 1}
	landed = scene{main: h.squash, merged: []int{1, 2, 3}}
	return queued, ejected, requeued, landed
}

// expectStacked fails unless each open branch adds only its own file to the one
// below it, the lowest to main.
func (h *recoveryHub) expectStacked() {
	h.t.Helper()
	for _, member := range []struct {
		number      int
		below, file string
	}{{2, h.squash, "b"}, {3, h.head(2), "c"}} {
		n, below, file := member.number, member.below, member.file
		head := h.head(n)
		if got := h.f.repo.git("rev-list", "--parents", "-n", "1", head); got != head+" "+below {
			h.t.Errorf("branch-%d is %q, want one commit on %s", n, got, below)
		}
		if got := h.f.repo.git("diff", "--name-only", below, head); got != file {
			h.t.Errorf("branch-%d changes %q, want %q", n, got, file)
		}
	}
}

func TestWatchRecoversStack(t *testing.T) {
	for _, tc := range []struct {
		name string
		// rebased names the branches GitHub rebased itself before watch
		// looked.
		rebased []int
	}{
		{name: "restacks the open pull requests"},
		{name: "queues branches GitHub already rebased without pushing", rebased: []int{2, 3}},
		{name: "restacks only what GitHub has not rebased", rebased: []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRecoveryHub(t)
			if err, out := h.enqueue(); err != nil {
				t.Fatalf("enqueue = %v; output:\n%s", err, out)
			}
			queued, ejected, requeued, landed := h.scenes()
			want := map[int]string{}
			below := h.squash
			for _, n := range tc.rebased {
				below = h.f.repo.commit(below, map[string]string{map[int]string{2: "b", 3: "c"}[n]: fmt.Sprintf("change %d\n", n)})
				h.move(n, below)
				want[n] = below
			}
			remote := h.f.repo.dir
			if len(tc.rebased) == 2 {
				// Any rebase would fail against it.
				remote = h.path("no-remote")
			}
			waiting := ejected
			waiting.unretargeted = true

			err, out := h.watch(remote, queued, waiting, ejected, requeued, landed)

			if err != nil {
				t.Fatalf("watch = %v; output:\n%s", err, out)
			}
			h.expectStacked()
			for n, head := range want {
				if got := h.head(n); got != head {
					t.Errorf("branch-%d moved from %s, as GitHub left it, to %s", n, head, got)
				}
			}
			if !strings.Contains(out, "waiting for GitHub to retarget #2 to main") {
				t.Errorf("watch did not wait for the retarget; output:\n%s", out)
			}
			merges := h.merges()
			if len(merges) != 2 || merges[1] != h.head(3) {
				t.Errorf("merge requests named %v, want the enqueue and one for %s; output:\n%s", merges, h.head(3), out)
			}

			// The retry is on record before the request it covers, so a watch
			// stopped in between does not repeat it.
			calls := h.calls()
			requests := 0
			var recorded []string
			for _, call := range calls {
				if strings.Contains(call, "merge_action=") {
					requests++
				}
				if requests == 1 && strings.Contains(call, "--method POST") {
					recorded = append(recorded, call)
				}
			}
			if len(recorded) != 2 {
				t.Errorf("comments written between the two merge requests = %v, want one each on #2 and #3", recorded)
			}
		})
	}
}

func TestWatchGivesUpOnRetarget(t *testing.T) {
	h := newRecoveryHub(t)
	if err, out := h.enqueue(); err != nil {
		t.Fatalf("enqueue = %v; output:\n%s", err, out)
	}
	queued, ejected, _, _ := h.scenes()
	ejected.unretargeted = true
	below, head := h.head(1), h.head(2)
	h.retargetWait = time.Nanosecond

	err, out := h.watch(h.path("no-remote"), queued, ejected, ejected)

	if !errors.Is(err, errConflict) {
		t.Fatalf("watch = %v, want errConflict; output:\n%s", err, out)
	}
	for _, want := range []string{
		"GitHub did not retarget #2 to main",
		"git rebase --onto origin/main " + below + " origin/branch-2\n",
		"git push origin HEAD:refs/heads/branch-2-main\n",
		"gh pr close 2\n",
		"restack the pull requests above #2",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "run katl-queue enqueue 3") {
		t.Errorf("output tells to queue the stack that cannot be retargeted:\n%s", out)
	}
	if got := h.head(2); got != head || len(h.merges()) != 1 {
		t.Errorf("branch-2 = %s, merge requests %v; want %s and only the enqueue's", got, h.merges(), head)
	}
}

// GitHub rebases a retargeted branch within seconds, which can be after watch
// read it and before watch pushes.
func TestWatchRetriesWhenGitHubRebasesFirst(t *testing.T) {
	h := newRecoveryHub(t)
	if err, out := h.enqueue(); err != nil {
		t.Fatalf("enqueue = %v; output:\n%s", err, out)
	}
	queued, ejected, requeued, landed := h.scenes()
	rebased := h.f.repo.commit(h.squash, map[string]string{"b": "change 2\n"})
	h.pushOnCompare(2, rebased)

	err, out := h.watch(h.f.repo.dir, queued, ejected, ejected, requeued, landed)

	if err != nil {
		t.Fatalf("watch = %v; output:\n%s", err, out)
	}
	h.expectStacked()
	if got := h.head(2); got != rebased {
		t.Errorf("branch-2 moved from %s, as GitHub left it, to %s", rebased, got)
	}
	if merges := h.merges(); len(merges) != 2 || merges[1] != h.head(3) {
		t.Errorf("merge requests named %v, want the enqueue and one for %s; output:\n%s", merges, h.head(3), out)
	}
}

func TestWatchLeavesStackOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare changes what GitHub holds after the enqueue.
		prepare func(*recoveryHub)
		// ejected changes the scene the first ejection shows.
		ejected func(*scene)
		want    string
		// pushed marks a case that gives up only after watch pushed.
		pushed bool
	}{
		{name: "failed checks", ejected: func(s *scene) { s.removed = map[int]string{2: "failed_checks", 3: removalStackInvalidated} },
			want: "#2 was removed from the queue: failed_checks"},
		{name: "a conflict deeper than the queue builds", ejected: func(s *scene) { s.limit = 1 },
			want: "#2 was removed from the queue as merge_conflict 2 deep in the stack, and the queue builds 1 entries at once"},
		{name: "a head pushed since the enqueue",
			prepare: func(h *recoveryHub) { h.move(3, h.f.repo.commit(h.head(3), map[string]string{"c": "edited\n"})) },
			want:    "#3 changed since it was enqueued"},
		// The same marker no longer covers a head that adds more to its new
		// base than it added to the one it was enqueued on.
		// The head is the one on GitHub, but on that base it added more than
		// it does now. Restacking drops the rest, so only the check before
		// the request can tell.
		{name: "a record of the same head on another base",
			prepare: func(h *recoveryHub) {
				data, err := os.ReadFile(h.path("comments-2"))
				if err != nil {
					h.t.Fatal(err)
				}
				recorded := h.head(2) + ":" + h.head(1) + ":"
				if !bytes.Contains(data, []byte(recorded)) {
					h.t.Fatalf("no record of %s in %s", recorded, data)
				}
				h.write("comments-2", bytes.ReplaceAll(data, []byte(recorded), []byte(h.head(2)+":"+h.f.base+":")))
			},
			want: "#2 changed since it was enqueued", pushed: true},
		// The first two readings are the ones that find the ejection and
		// confirm the restack.
		{name: "a push while watch queues the stack",
			prepare: func(h *recoveryHub) {
				h.pushOnRead(3, 3, h.f.repo.commit(h.head(3), map[string]string{"c": "edited\n"}))
			},
			want: "#3 changed since it was enqueued", pushed: true},
		{name: "a rebase that adds to the change",
			prepare: func(h *recoveryHub) {
				carried := h.f.repo.commit(h.squash, map[string]string{"b": "change 2\n", "a": "dropped by the squash\n"})
				h.move(2, carried)
				h.move(3, h.f.repo.commit(carried, map[string]string{"c": "change 3\n"}))
			},
			want: "#2 changed since it was enqueued"},
		{name: "no record of an enqueue",
			prepare: func(h *recoveryHub) {
				if err := os.Remove(h.path("comments-2")); err != nil {
					h.t.Fatal(err)
				}
			},
			want: "#2 was not queued by katl-queue enqueue"},
		{name: "a retry that cannot be recorded",
			prepare: func(h *recoveryHub) { h.write("readonly", nil) },
			want:    "HTTP 403", pushed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRecoveryHub(t)
			if err, out := h.enqueue(); err != nil {
				t.Fatalf("enqueue = %v; output:\n%s", err, out)
			}
			queued, ejected, _, _ := h.scenes()
			if tc.prepare != nil {
				tc.prepare(h)
			}
			if tc.ejected != nil {
				tc.ejected(&ejected)
			}
			before := []string{h.head(2), h.head(3)}

			err, out := h.watch(h.f.repo.dir, queued, ejected)

			if !errors.Is(err, errConflict) {
				t.Errorf("watch = %v, want it to end unmerged; output:\n%s", err, out)
			}
			for _, want := range []string{"stack #57: not queueing it again", tc.want, "run katl-queue enqueue 3", "removed from the queue at"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if merges := h.merges(); len(merges) != 1 {
				t.Errorf("merge requests named %v, want only the enqueue", merges)
			}
			if after := []string{h.head(2), h.head(3)}; !tc.pushed && !slices.Equal(after, before) {
				t.Errorf("heads moved from %v to %v", before, after)
			}
		})
	}
}

func TestWatchRetriesOncePerEnqueue(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted=%t", restarted), func(t *testing.T) {
			h := newRecoveryHub(t)
			if err, out := h.enqueue(); err != nil {
				t.Fatalf("enqueue = %v; output:\n%s", err, out)
			}
			queued, ejected, requeued, landed := h.scenes()
			// #2 merges and ejects #3, which would be recovered had watch not
			// queued the stack again already.
			again := scene{main: h.squash, merged: []int{1}, queued: []int{2}, removed: map[int]string{3: removalStackInvalidated}, round: 2}
			merged := scene{main: h.squash, merged: []int{1, 2}, removed: again.removed, round: 2}

			var err error
			var out string
			if restarted {
				if err, out = h.watch(h.f.repo.dir, queued, ejected, requeued, landed); err != nil {
					t.Fatalf("first watch = %v; output:\n%s", err, out)
				}
				err, out = h.watch(h.f.repo.dir, requeued, again, merged)
			} else {
				err, out = h.watch(h.f.repo.dir, queued, ejected, requeued, again, merged)
			}

			if !errors.Is(err, errConflict) || !strings.Contains(out, "#3 was removed again after watch queued the stack again") {
				t.Errorf("watch = %v, want it to give up on #3; output:\n%s", err, out)
			}
			if merges := h.merges(); len(merges) != 2 {
				t.Errorf("merge requests named %v, want the enqueue and one retry", merges)
			}

			// Enqueueing again allows another recovery.
			if err, out := h.enqueueAgain(merged); err != nil {
				t.Fatalf("enqueue = %v; output:\n%s", err, out)
			}
			before := scene{main: h.squash, merged: []int{1, 2}, queued: []int{3}, removed: merged.removed, round: 2}
			third := merged
			third.round = 3
			rejoined := before
			rejoined.round = 3
			err, out = h.watch(h.f.repo.dir, before, third, rejoined, landed)
			if err != nil {
				t.Errorf("watch after the second enqueue = %v; output:\n%s", err, out)
			}
			if merges := h.merges(); len(merges) != 4 {
				t.Errorf("merge requests named %v, want a second enqueue and its retry", merges)
			}
		})
	}
}

// enqueueAgain queues #3 from the scene.
func (h *recoveryHub) enqueueAgain(s scene) (error, string) {
	h.t.Helper()
	h.show(s)
	var out bytes.Buffer
	err := enqueueAtHead(h.t.Context(), h.client(), 3, "", false, &out)
	return err, out.String()
}

func TestEnqueueStackWithoutRecordQueuesNothing(t *testing.T) {
	h := newRecoveryHub(t)
	h.write("readonly", nil)

	err, out := h.enqueue()

	if err == nil || len(h.merges()) != 0 {
		t.Errorf("enqueue = %v with merge requests %v, want a failure and none; output:\n%s", err, h.merges(), out)
	}
}

func TestDecideStackRecovery(t *testing.T) {
	removal := func(id, reason string) *removalEvent { return &removalEvent{ID: id, Reason: reason} }
	admitted := stackHistory{admitted: &stackAdmission{removal: "-"}}
	ejected := func(number int, reason string) stackMemberState {
		return stackMemberState{number: number, removal: removal(fmt.Sprint("r", number), reason), history: admitted}
	}
	merged := stackMemberState{number: 1, merged: true}
	queued := func(number int) stackMemberState {
		return stackMemberState{number: number, queued: true, history: admitted}
	}
	dequeued := ejected(3, removalManual)
	dequeued.history.dequeued = true
	earlier := ejected(2, removalMergeConflict)
	earlier.history.admitted = &stackAdmission{removal: "r2"}
	deep := func(reason string, depth int) stackMemberState {
		m := ejected(5, reason)
		m.history.admitted = &stackAdmission{removal: "-", depth: depth}
		return m
	}

	for _, tc := range []struct {
		name    string
		members []stackMemberState
		// limit is the queue's build limit.
		limit int
		want  recoveryKind
	}{
		{name: "ejected after the one below merged", members: []stackMemberState{merged, ejected(2, removalStackInvalidated)}, want: recoveryRun},
		{name: "a member katl-queue dequeued after the ejection", members: []stackMemberState{merged, ejected(2, removalMergeConflict), dequeued}, want: recoveryRun},
		{name: "a member dequeued by hand", members: []stackMemberState{merged, ejected(2, removalMergeConflict), ejected(3, removalManual)}, want: recoveryEscalate},
		{name: "the one below still queued", members: []stackMemberState{queued(1), ejected(2, removalStackInvalidated)}, want: recoveryWait},
		{name: "one above still queued", members: []stackMemberState{merged, ejected(2, removalMergeConflict), queued(3)}, want: recoveryWait},
		{name: "the one below shown as removed by its merge",
			members: []stackMemberState{{number: 1, removal: removal("r1", "merged"), history: admitted}, ejected(2, removalStackInvalidated)}, want: recoveryWait},
		{name: "the one below closed", members: []stackMemberState{{number: 1, closed: true}, ejected(2, removalStackInvalidated)}, want: recoveryEscalate},
		{name: "nothing below merged", members: []stackMemberState{ejected(1, removalMergeConflict), ejected(2, removalStackInvalidated)}, want: recoveryEscalate},
		{name: "a removal before the latest enqueue", members: []stackMemberState{merged, earlier}, want: recoveryNone},
		{name: "still queued", members: []stackMemberState{merged, queued(2)}, want: recoveryNone},
		// The limit's refusal does not wait for those below to land.
		{name: "a conflict past the build limit", members: []stackMemberState{queued(4), deep(removalMergeConflict, 5)}, limit: 4, want: recoveryEscalate},
		{name: "a conflict at the build limit", members: []stackMemberState{merged, deep(removalMergeConflict, 4)}, limit: 4, want: recoveryRun},
		{name: "an invalidation past the build limit", members: []stackMemberState{merged, deep(removalStackInvalidated, 5)}, limit: 4, want: recoveryRun},
		{name: "an unknown build limit", members: []stackMemberState{merged, deep(removalMergeConflict, 5)}, want: recoveryRun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideStackRecovery(tc.members, tc.limit); got.kind != tc.want {
				t.Errorf("step = %+v, want kind %d", got, tc.want)
			}
		})
	}
}
