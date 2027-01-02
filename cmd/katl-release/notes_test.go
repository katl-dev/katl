package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/releaseversion"
)

const (
	notesCommit  = "3333333333333333333333333333333333333333"
	notesTree    = "4444444444444444444444444444444444444444"
	baseTree     = "5555555555555555555555555555555555555555"
	emptyBlob    = "7777777777777777777777777777777777777777"
	foldCommit   = "6666666666666666666666666666666666666666"
	movedHead    = "8888888888888888888888888888888888888888"
	guidance     = "Upgrade first.\n"
	notesVersion = "docs/releases/2026.12.1.md"

	cutVersionNotes = repoPrefix + "contents/" + notesVersion + "?ref=" + cutCommit
	notesBranchRefs = repoPrefix + "git/matching-refs/heads/release-notes/2026.12.1?per_page=100"
	foldBranchRefs  = repoPrefix + "git/matching-refs/heads/release-notes-fold/2026.12.1?per_page=100"
	foldPulls       = repoPrefix + "pulls?head=katl-dev:release-notes-fold/2026.12.1&base=main&state=all&per_page=100"
	notesPulls      = repoPrefix + "pulls?head=katl-dev:release-notes/2026.12.1&base=main&state=all&per_page=100"
	mainRefs        = repoPrefix + "git/matching-refs/heads/main?per_page=100"
)

// ghRun is one call of the shared automation code, which sends JSON on
// standard input.
type ghRun struct {
	method, endpoint string
	body             map[string]any
}

// notesWorld serves a cut whose commit holds guidance. It records the calls
// of the shared automation code in runs and every other write in calls.
type notesWorld struct {
	t     *testing.T
	f     *fakeGitHub
	runs  []ghRun
	calls []string
	// merges records the pull requests that auto-merge was enabled on, as
	// "number head".
	merges []string
	// headFiles are the notes files at the notes commit; a missing key is
	// an absent file.
	headFiles map[string][]byte
	// refs holds branches that exist for the runner's ref lookups, with the
	// parents of their heads.
	foldHead    string
	foldParents []string
	// fail holds the errors that the next runs of "METHOD suffix" return.
	fail map[string][]error
}

func newNotesWorld(t *testing.T) *notesWorld {
	w := &notesWorld{t: t, f: cutWorld(t)}
	w.f.raw = map[string][]byte{cutNotes: []byte(guidance)}
	w.f.responses[cutVersionNotes] = &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
	w.f.pages[cutRuns] = nil
	w.f.pages[notesBranchRefs] = []any{[]any{}}
	w.f.pages[notesPulls] = []any{[]any{}}
	w.f.pages[followBranch] = []any{[]any{}}
	w.f.pages[foldBranchRefs] = []any{[]any{}}
	w.f.pages[foldPulls] = []any{[]any{}}
	w.f.pages[mainRefs] = []any{[]any{map[string]any{"ref": "refs/heads/main", "object": map[string]string{"sha": cutCommit, "type": "commit"}}}}
	w.f.pages[repoPrefix+"issues/60/comments?per_page=100"] = []any{[]any{}}
	return w
}

// serveNotesBranch makes GitHub show a finished cut with guidance: the notes
// commit and the version commit above it.
func (w *notesWorld) serveNotesBranch() {
	w.f.cutBranch(versionCommit)
	w.f.serveVersionCommit(notesCommit, versionCommit)
	w.f.responses[repoPrefix+"git/commits/"+notesCommit] = map[string]any{"parents": []any{map[string]string{"sha": cutCommit}}}
	w.serveAhead(versionCommit, notesCommit)
	w.headFiles = map[string][]byte{"next.md": {}, "2026.12.1.md": []byte(guidance)}
}

// serveAhead makes GitHub report head as descending from the cut commit with
// first as the first commit above it.
func (w *notesWorld) serveAhead(head, first string) {
	w.f.responses[repoPrefix+"compare/"+cutCommit+"..."+head+"?per_page=1"] = map[string]any{
		"status": "ahead", "commits": []any{map[string]string{"sha": first}}}
}

func (w *notesWorld) read(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
	if path, ok := strings.CutSuffix(endpoint, "?ref="+notesCommit); ok {
		body, exists := w.headFiles[path[strings.LastIndex(path, "/")+1:]]
		if !exists {
			return nil, &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
		}
		return body, nil
	}
	return w.f.read(ctx, endpoint, paginate, accept)
}

func (w *notesWorld) reader() *reader {
	r := newTestReader(w.f)
	r.read = w.read
	r.gh = w.gh
	return r
}

// gh serves the shared automation code.
func (w *notesWorld) gh(_ context.Context, input []byte, args ...string) ([]byte, error) {
	if args[0] == "pr" {
		w.merges = append(w.merges, args[2]+" "+args[6])
		want := []string{"pr", "merge", args[2], "--auto", "--squash", "--match-head-commit", args[6], "--repo", "katl-dev/katl"}
		if !slices.Equal(args, want) {
			w.t.Fatalf("auto-merge = %q, want %q", args, want)
		}
		return nil, nil
	}
	method, endpoint := args[2], strings.TrimPrefix(args[3], repoPrefix)
	if bare, _, _ := strings.Cut(endpoint, "?"); bare != "" {
		endpoint = bare
	}
	var body map[string]any
	if input != nil {
		if err := json.Unmarshal(input, &body); err != nil {
			w.t.Fatalf("body of %s %s: %v", method, endpoint, err)
		}
	}
	w.runs = append(w.runs, ghRun{method, endpoint, body})
	for key, queue := range w.fail {
		if m, suffix, _ := strings.Cut(key, " "); m == method && strings.HasSuffix(endpoint, suffix) && len(queue) > 0 {
			w.fail[key] = queue[1:]
			return nil, queue[0]
		}
	}
	sha := func(v string) ([]byte, error) { return json.Marshal(map[string]string{"sha": v}) }
	switch {
	case method == "GET" && endpoint == "git/commits/"+cutCommit:
		return json.Marshal(map[string]any{"tree": map[string]string{"sha": baseTree}})
	case method == "GET" && endpoint == "git/commits/"+notesCommit:
		return json.Marshal(map[string]any{"tree": map[string]string{"sha": notesTree}})
	case method == "GET" && strings.HasPrefix(endpoint, "git/commits/"):
		parents := []map[string]string{}
		for _, p := range w.foldParents {
			parents = append(parents, map[string]string{"sha": p})
		}
		return json.Marshal(map[string]any{"parents": parents})
	case method == "GET" && endpoint == "git/ref/heads/release-notes-fold/2026.12.1":
		if w.foldHead == "" {
			return nil, ghExit("gh: Not Found (HTTP 404)")
		}
		return json.Marshal(map[string]any{"object": map[string]string{"sha": w.foldHead}})
	case method == "GET" && strings.HasPrefix(endpoint, "contents/"):
		return json.Marshal(map[string]string{"content": ""})
	case method == "POST" && endpoint == "git/blobs":
		return sha(emptyBlob)
	case method == "POST" && endpoint == "git/trees":
		return sha(notesTree)
	case method == "POST" && endpoint == "git/commits":
		if strings.Contains(fmt.Sprint(body["message"]), "fold") {
			return sha(foldCommit)
		}
		if strings.Contains(fmt.Sprint(body["message"]), "record") {
			return sha(versionCommit)
		}
		return sha(notesCommit)
	case method == "POST" && endpoint == "git/refs":
		ref, target := body["ref"].(string), body["sha"].(string)
		ref1 := []any{[]any{map[string]any{"ref": ref, "object": map[string]string{"sha": target, "type": "commit"}}}}
		switch ref {
		case "refs/heads/release-notes/2026.12.1":
			w.f.pages[notesBranchRefs] = ref1
		case "refs/heads/release-notes-fold/2026.12.1":
			w.f.pages[foldBranchRefs] = ref1
			w.foldHead = target
		default:
			switch {
			case target != versionCommit:
				w.f.cutBranch(target)
			case len(w.runsTo("POST", "git/commits")) > 1:
				w.serveNotesBranch()
			default:
				w.f.cutDone()
			}
		}
		return nil, nil
	case method == "POST" && endpoint == "pulls":
		number, key := 55, notesPulls
		if body["head"] == "release-notes-fold/2026.12.1" {
			number, key = 56, foldPulls
		}
		pr := map[string]any{"number": number, "state": "open", "html_url": fmt.Sprintf("https://github.com/katl-dev/katl/pull/%d", number),
			"head": map[string]string{"sha": fmt.Sprint(body["head"])}}
		// GitHub reports the head commit of the branch.
		pr["head"] = map[string]string{"sha": map[string]string{"release-notes/2026.12.1": notesCommit, "release-notes-fold/2026.12.1": foldCommit}[fmt.Sprint(body["head"])]}
		listed := w.f.pages[key]
		w.f.pages[key] = []any{append([]any{pr}, listed[0].([]any)...)}
		return json.Marshal(pr)
	}
	w.t.Fatalf("unexpected run %s %s %v", method, endpoint, body)
	return nil, nil
}

// call serves the other writes, and records them in calls.
func (w *notesWorld) call(name string, args ...string) ([]byte, error) {
	w.calls = append(w.calls, name+" "+strings.Join(args, " "))
	endpoint := strings.TrimPrefix(args[3], repoPrefix)
	switch endpoint {
	case "pulls/60":
		w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 60, "state": "closed"}}}
	case "issues/55/labels", "issues/56/labels", "issues/60/comments":
	case "issues/55":
		w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 55, "state": "open", "milestone": map[string]int{"number": 7},
			"html_url": "https://github.com/katl-dev/katl/pull/55", "head": map[string]string{"sha": notesCommit}}}}
	default:
		w.t.Fatalf("unexpected write %s %q", name, args)
	}
	return nil, nil
}

func (w *notesWorld) cut(command string) (string, error) {
	var out strings.Builder
	err := cut(context.Background(), []string{command, cutVersion, cutCommit}, &out, io.Discard, w.reader(), w.call)
	return out.String(), err
}

func (w *notesWorld) runsTo(method, endpoint string) []ghRun {
	var runs []ghRun
	for _, r := range w.runs {
		if r.method == method && r.endpoint == endpoint {
			runs = append(runs, r)
		}
	}
	return runs
}

func (w *notesWorld) callsTo(substr string) []string {
	var calls []string
	for _, c := range w.calls {
		if strings.Contains(c, substr) {
			calls = append(calls, c)
		}
	}
	return calls
}

// writes counts the writes of both kinds, excluding reads.
func (w *notesWorld) writes() int {
	n := len(w.calls) + len(w.merges)
	for _, r := range w.runs {
		if r.method != "GET" {
			n++
		}
	}
	return n
}

func TestCutBranchCreatesNotesCommit(t *testing.T) {
	// The notes commit must sit on the requested commit and change exactly
	// the two notes files, or the candidate and the final would build
	// different trees. The version record goes in a commit of its own above
	// it, because main receives the notes commit and must not claim a release.
	// The ref must point at the version commit.
	w := newNotesWorld(t)

	out, err := w.cut("cut-branch")
	if err != nil || !strings.Contains(out, "release/2026.12.1 exists at "+versionCommit) {
		t.Fatalf("cut-branch = %q, %v", out, err)
	}
	tree := w.runsTo("POST", "git/trees")
	if len(tree) != 2 || tree[0].body["base_tree"] != baseTree || tree[1].body["base_tree"] != notesTree {
		t.Fatalf("tree writes = %+v", tree)
	}
	entries := tree[0].body["tree"].([]any)
	first, second := entries[0].(map[string]any), entries[1].(map[string]any)
	if len(entries) != 2 || first["path"] != notesVersion || first["content"] != guidance ||
		second["path"] != "docs/releases/next.md" || second["sha"] != emptyBlob || second["content"] != nil {
		t.Fatalf("notes tree entries = %+v", entries)
	}
	assertVersionEntry(t, tree[1])
	commit := w.runsTo("POST", "git/commits")
	if len(commit) != 2 || commit[0].body["tree"] != notesTree || fmt.Sprint(commit[0].body["parents"]) != "["+cutCommit+"]" ||
		commit[0].body["message"] != "release: move the 2026.12.1 notes out of next.md\n\nRelease-Note: skip" ||
		fmt.Sprint(commit[1].body["parents"]) != "["+notesCommit+"]" {
		t.Fatalf("commit writes = %+v", commit)
	}
	ref := w.runsTo("POST", "git/refs")
	if len(ref) != 1 || ref[0].body["ref"] != "refs/heads/release/2026.12.1" || ref[0].body["sha"] != versionCommit || len(w.calls) != 0 {
		t.Fatalf("ref writes = %+v, other writes %q", ref, w.calls)
	}
}

func assertVersionEntry(t *testing.T, tree ghRun) {
	t.Helper()
	entries := tree.body["tree"].([]any)
	entry := entries[0].(map[string]any)
	if len(entries) != 1 || entry["path"] != "scripts/release-version.txt" || entry["content"] != "2026.12.1\n" {
		t.Fatalf("version tree entries = %+v", entries)
	}
}

func TestCutBranchWithoutGuidance(t *testing.T) {
	// Whitespace-only and absent guidance record the version directly on the
	// requested commit.
	for name, raw := range map[string][]byte{"absent": nil, "whitespace": []byte(" \n\n"), "empty": {}} {
		t.Run(name, func(t *testing.T) {
			w := newNotesWorld(t)
			delete(w.f.raw, cutNotes)
			if raw != nil {
				w.f.raw[cutNotes] = raw
			} else {
				w.f.responses[cutNotes] = &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
			}

			if _, err := w.cut("cut-branch"); err != nil {
				t.Fatal(err)
			}
			tree, commit, ref := w.runsTo("POST", "git/trees"), w.runsTo("POST", "git/commits"), w.runsTo("POST", "git/refs")
			if len(tree) != 1 || len(commit) != 1 || fmt.Sprint(commit[0].body["parents"]) != "["+cutCommit+"]" ||
				len(ref) != 1 || ref[0].body["sha"] != versionCommit || len(w.calls) != 0 {
				t.Fatalf("runs = %+v, calls %q", w.runs, w.calls)
			}
			assertVersionEntry(t, tree[0])
		})
	}
}

func TestCutBranchRefusesAmbiguousNotes(t *testing.T) {
	// Guidance beside an existing version file cannot say which wins.
	w := newNotesWorld(t)
	w.f.raw[cutVersionNotes] = []byte("other\n")
	delete(w.f.responses, cutVersionNotes)

	_, err := w.cut("cut-branch")
	assertErrorContains(t, err, "docs/releases/next.md holds guidance", "docs/releases/2026.12.1.md exists")
	if w.writes() != 0 {
		t.Fatalf("runs = %+v, calls %q", w.runs, w.calls)
	}
}

func TestCutBranchRequiresVersionCommit(t *testing.T) {
	// A branch that lacks the record, or records another version, would not
	// build as this release.
	for name, broken := range map[string]func(*notesWorld){
		"notes commit only": func(w *notesWorld) {
			w.f.cutBranch(notesCommit)
			w.serveAhead(notesCommit, notesCommit)
			w.f.responses[repoPrefix+"compare/"+notesCommit+"..."+notesCommit+"?per_page=1"] = map[string]string{"status": "identical"}
		},
		"another version": func(w *notesWorld) { w.f.raw[versionRecord] = []byte("2026.12.0\n") },
		"no record": func(w *notesWorld) {
			delete(w.f.raw, versionRecord)
			w.f.responses[versionRecord] = &apiError{status: 404, text: "not found"}
		},
		"not on the notes commit": func(w *notesWorld) {
			w.f.responses[repoPrefix+"git/commits/"+versionCommit] = map[string]any{"parents": []any{map[string]string{"sha": otherParent}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newNotesWorld(t)
			w.serveNotesBranch()
			broken(w)

			_, err := w.cut("cut-branch")
			assertErrorContains(t, err, "the requested commit is "+cutCommit)
			if w.writes() != 0 {
				t.Fatalf("runs = %+v", w.runs)
			}
		})
	}
}

func TestCutBranchAtNotesCommitIsCut(t *testing.T) {
	// A rerun must accept its own commits without writing, and
	// neither the branch step nor the workflow may touch milestones or PRs.
	w := newNotesWorld(t)
	w.serveNotesBranch()

	out, err := w.cut("cut-branch")
	if err != nil || !strings.Contains(out, "release/2026.12.1 is already cut at "+versionCommit) || w.writes() != 0 {
		t.Fatalf("cut-branch = %q, %v, runs %+v, calls %q", out, err, w.runs, w.calls)
	}
}

func TestCutBranchAtRevisionWithGuidance(t *testing.T) {
	// A branch at the revision that still has guidance would publish
	// without it, so it is not a finished cut.
	w := newNotesWorld(t)
	w.f.cutBranch(cutCommit)

	_, err := w.cut("cut-branch")
	assertErrorContains(t, err, "exists at "+cutCommit, "Delete the branch and cut again")
	if w.writes() != 0 {
		t.Fatalf("runs = %+v", w.runs)
	}
}

func TestCutBranchRefusesOtherHeads(t *testing.T) {
	// Only R, or a descendant that starts with the notes commit, counts as
	// this cut. A child of R without the notes file, with other notes, or
	// that leaves guidance in next.md is somebody else's commit.
	for _, tc := range []struct {
		name          string
		parents       []string
		version, next string
	}{
		{"two parents", []string{cutCommit, otherParent}, guidance, ""},
		{"other parent", []string{otherParent}, guidance, ""},
		{"other notes", []string{cutCommit}, "other\n", ""},
		{"no notes file", []string{cutCommit}, "", ""},
		{"guidance left", []string{cutCommit}, guidance, "left\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newNotesWorld(t)
			w.serveNotesBranch()
			var parents []any
			for _, p := range tc.parents {
				parents = append(parents, map[string]string{"sha": p})
			}
			w.f.responses[repoPrefix+"git/commits/"+notesCommit] = map[string]any{"parents": parents}
			w.headFiles["next.md"] = []byte(tc.next)
			if tc.version == "" {
				delete(w.headFiles, "2026.12.1.md")
			} else {
				w.headFiles["2026.12.1.md"] = []byte(tc.version)
			}

			_, err := w.cut("cut-branch")
			assertErrorContains(t, err, versionCommit, "the requested commit is "+cutCommit)
			if w.writes() != 0 {
				t.Fatalf("runs = %+v", w.runs)
			}
		})
	}
}

func TestCutBranchDescendantWithoutNotes(t *testing.T) {
	// A cut at a commit without guidance makes no notes commit, so a
	// backport on top of it must not make the cut fail on resume.
	w := newNotesWorld(t)
	delete(w.f.raw, cutNotes)
	w.f.responses[cutNotes] = &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
	w.f.cutBranch(movedHead)
	w.f.serveVersionCommit(cutCommit, movedHead)

	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "is already cut at "+movedHead) || len(w.runs) != 0 {
		t.Fatalf("cut = %q, %v, runs %+v", out, err, w.runs)
	}
}

func TestCutOpensNotesPR(t *testing.T) {
	// A branch carrying the notes commit needs the same change on main.
	// One PR, one notes branch, auto-merge pinned to the PR's head each
	// run, and nothing else.
	w := newNotesWorld(t)
	w.serveNotesBranch()

	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "Opened https://github.com/katl-dev/katl/pull/55") || !strings.Contains(out, "Auto-merge is on") {
		t.Fatalf("cut = %q, %v", out, err)
	}
	if got := w.runsTo("POST", "git/refs"); len(got) != 1 || got[0].body["ref"] != "refs/heads/release-notes/2026.12.1" || got[0].body["sha"] != notesCommit {
		t.Fatalf("ref writes = %+v", got)
	}
	pr := w.runsTo("POST", "pulls")
	if len(pr) != 1 || pr[0].body["head"] != "release-notes/2026.12.1" || pr[0].body["base"] != "main" ||
		pr[0].body["title"] != "release: move the 2026.12.1 notes out of next.md" || !strings.HasSuffix(pr[0].body["body"].(string), "\n\nRelease-Note: skip") {
		t.Fatalf("PR writes = %+v", pr)
	}
	if got := w.callsTo("labels"); len(got) != 1 || !strings.Contains(got[0], "-f labels[]=documentation -f labels[]=area: release") {
		t.Fatalf("label writes = %q", got)
	}
	if !slices.Equal(w.merges, []string{"55 " + notesCommit}) {
		t.Fatalf("merges = %q", w.merges)
	}

	w.runs, w.calls, w.merges = nil, nil, nil
	out, err = w.cut("cut")
	if err != nil || strings.Contains(out, "Opened") || len(w.runsTo("POST", "pulls")) != 0 || len(w.runsTo("POST", "git/refs")) != 0 || len(w.merges) != 1 {
		t.Fatalf("rerun = %q, %v, runs %+v, merges %q", out, err, w.runs, w.merges)
	}
}

func TestCutNotesAlreadyOnMain(t *testing.T) {
	// Judged from main's content, notes that reached main need no PR, even
	// when the PR that carried them was closed.
	w := newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 55, "state": "closed", "html_url": "https://github.com/katl-dev/katl/pull/55"}}}
	w.f.raw[cutVersionNotes] = []byte(guidance)
	delete(w.f.responses, cutVersionNotes)

	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "Main already has "+notesVersion) || w.writes() != 0 {
		t.Fatalf("cut = %q, %v, runs %+v, calls %q", out, err, w.runs, w.calls)
	}
}

func TestCutNotesPRWithoutBranchGuidanceNeeded(t *testing.T) {
	// A branch at the requested commit has no change for main.
	w := newNotesWorld(t)
	delete(w.f.raw, cutNotes)
	w.f.responses[cutNotes] = &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
	w.f.cutDone()

	out, err := w.cut("cut")
	if err != nil || strings.Contains(out, "pull") || w.writes() != 0 {
		t.Fatalf("cut = %q, %v, writes %d", out, err, w.writes())
	}
}

func TestCutNotesPRStates(t *testing.T) {
	// A notes branch at another commit would open a PR for the wrong
	// change. A PR closed without merging leaves main without the notes, so
	// a new PR opens from the same branch. A merged PR is done.
	w := newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[notesBranchRefs] = []any{[]any{map[string]any{"ref": "refs/heads/release-notes/2026.12.1", "object": map[string]string{"sha": movedMain, "type": "commit"}}}}
	_, err := w.cut("cut")
	assertErrorContains(t, err, "release-notes/2026.12.1 exists at "+movedMain, "scripts/katl-release cut 2026.12.1 "+cutCommit+" to resume")
	if len(w.runsTo("POST", "pulls")) != 0 {
		t.Fatalf("runs = %+v", w.runs)
	}

	w = newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[notesBranchRefs] = []any{[]any{map[string]any{"ref": "refs/heads/release-notes/2026.12.1", "object": map[string]string{"sha": notesCommit, "type": "commit"}}}}
	w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 54, "state": "closed", "html_url": "https://github.com/katl-dev/katl/pull/54"}}}
	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "Opened https://github.com/katl-dev/katl/pull/55") || len(w.runsTo("POST", "git/refs")) != 0 || len(w.runsTo("POST", "pulls")) != 1 {
		t.Fatalf("closed PR: %q, %v, runs %+v", out, err, w.runs)
	}

	w = newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 54, "state": "closed", "merged_at": "2026-12-02T00:00:00Z", "html_url": "https://github.com/katl-dev/katl/pull/54"}}}
	out, err = w.cut("cut")
	if err != nil || !strings.Contains(out, "is merged") || w.writes() != 0 {
		t.Fatalf("merged PR: %q, %v, runs %+v", out, err, w.runs)
	}
}

func TestCutNotesPRKeepsReleaseMilestone(t *testing.T) {
	// The notes PR belongs to the release's milestone, once, so the
	// milestone cannot close before main has the notes.
	w := newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[cutMilestones] = []any{[]any{map[string]any{"number": 7, "title": "v2026.12.1", "state": "open"}}}
	write := func(_ context.Context, name string, args ...string) ([]byte, error) { return w.call(name, args...) }

	for range 2 {
		if err := ensureNotesPR(context.Background(), io.Discard, w.reader(), write, mustVersion(t, cutVersion), notesCommit); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.callsTo("issues/55 "); len(got) != 1 || !strings.HasSuffix(got[0], "-F milestone=7") {
		t.Fatalf("milestone writes = %q", got)
	}

	// A list without the milestone must not leave the PR outside it
	// unnoticed.
	w = newNotesWorld(t)
	w.serveNotesBranch()
	w.f.pages[cutMilestones] = []any{[]any{}}
	err := ensureNotesPR(context.Background(), io.Discard, w.reader(), write, mustVersion(t, cutVersion), notesCommit)
	assertErrorContains(t, err, "no milestone v2026.12.1", "was not added")
}

func TestCutResumesAfterBranchMoved(t *testing.T) {
	// A backport landing on the release branch must not make a repeat cut
	// fail, and the notes branch must still point at the notes commit.
	w := newNotesWorld(t)
	w.serveNotesBranch()
	w.f.cutBranch(movedHead)
	w.serveAhead(movedHead, notesCommit)
	w.f.serveVersionCommit(notesCommit, movedHead)

	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "is already cut at "+movedHead) {
		t.Fatalf("cut = %q, %v", out, err)
	}
	if got := w.runsTo("POST", "git/refs"); len(got) != 1 || got[0].body["sha"] != notesCommit {
		t.Fatalf("ref writes = %+v, want the notes branch at the notes commit", got)
	}

	// A head above the requested commit that did not start with the notes
	// commit is somebody else's work.
	w.serveAhead(movedHead, otherParent)
	w.f.responses[repoPrefix+"git/commits/"+otherParent] = map[string]any{"parents": []any{map[string]string{"sha": movedMain}}}
	_, err = w.cut("cut")
	assertErrorContains(t, err, movedHead, "the requested commit is "+cutCommit)
}

func TestCutResumeNamesTheResolvedCommit(t *testing.T) {
	// A branch name in the hint would resolve to a later commit on the
	// rerun.
	w := newCycleWorld(t)
	w.f.responses[repoPrefix+"commits/main"] = map[string]string{"sha": cutCommit}
	delete(w.milestones, 7)
	r := newTestReader(w.f)
	r.read = w.read

	err := cut(context.Background(), []string{"cut", cutVersion, "main"}, io.Discard, io.Discard, r, w.write)
	assertErrorContains(t, err, "scripts/katl-release cut 2026.12.1 "+cutCommit+" to resume")
}

func TestCutNotesWritesRetryOnlyWhenSafe(t *testing.T) {
	// Reading and content-addressed objects may be retried. A commit may
	// not, because a lost response could leave a second commit behind.
	transient := ghExit("gh: Bad Gateway (HTTP 502)")

	w := newNotesWorld(t)
	w.fail = map[string][]error{"POST git/trees": {transient}}
	if _, err := w.cut("cut-branch"); err != nil || len(w.runsTo("POST", "git/trees")) != 3 {
		t.Fatalf("cut-branch = %v after %d tree writes, want a retry", err, len(w.runsTo("POST", "git/trees")))
	}

	w = newNotesWorld(t)
	w.fail = map[string][]error{"POST git/commits": {transient}}
	_, err := w.cut("cut-branch")
	if err == nil || len(w.runsTo("POST", "git/commits")) != 1 || len(w.runsTo("POST", "git/refs")) != 0 {
		t.Fatalf("cut-branch = %v after %d commit writes", err, len(w.runsTo("POST", "git/commits")))
	}
}

func newFoldWorld(t *testing.T, next string) *notesWorld {
	w := newNotesWorld(t)
	w.f.raw[cutNotes] = []byte(next)
	w.f.raw[cutVersionNotes] = []byte(guidance)
	delete(w.f.responses, cutVersionNotes)
	return w
}

func (w *notesWorld) fold(apply bool) (string, error) {
	var out strings.Builder
	write := func(_ context.Context, name string, args ...string) ([]byte, error) { return w.call(name, args...) }
	err := foldNotesBack(context.Background(), &out, w.reader(), write, mustVersion(w.t, cutVersion), apply)
	return out.String(), err
}

func TestFoldNotesBack(t *testing.T) {
	// Main already has the notes of an abandoned version. They must return
	// to next.md in one PR, with the version file removed and any newer
	// guidance kept.
	for _, tc := range []struct{ name, next, want string }{
		{"empty next.md", "", guidance},
		{"existing guidance", "Newer.\n", "Upgrade first.\n\nNewer.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFoldWorld(t, tc.next)
			w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 60, "state": "open", "html_url": "https://github.com/katl-dev/katl/pull/60"}}}

			out, err := w.fold(true)
			if err != nil || !strings.Contains(out, "Closed notes PR #60.") || !strings.Contains(out, "pull/56") {
				t.Fatalf("fold = %q, %v", out, err)
			}
			if got := w.callsTo("issues/60/comments"); len(got) != 1 || !strings.Contains(got[0], "will not ship") {
				t.Fatalf("comment writes = %q", got)
			}
			if got := w.callsTo("pulls/60"); len(got) != 1 || !strings.HasSuffix(got[0], "-f state=closed") {
				t.Fatalf("close writes = %q", got)
			}
			tree := w.runsTo("POST", "git/trees")
			if len(tree) != 1 || tree[0].body["base_tree"] != baseTree {
				t.Fatalf("tree writes = %+v", tree)
			}
			entries := tree[0].body["tree"].([]any)
			next, gone := entries[0].(map[string]any), entries[1].(map[string]any)
			if next["path"] != "docs/releases/next.md" || next["content"] != tc.want || gone["path"] != notesVersion || gone["sha"] != nil || gone["content"] != nil {
				t.Fatalf("tree entries = %+v, want next.md to hold %q and the version file deleted", entries, tc.want)
			}
			if got := w.runsTo("POST", "git/commits"); len(got) != 1 || fmt.Sprint(got[0].body["parents"]) != "["+cutCommit+"]" {
				t.Fatalf("commit writes = %+v, want one on main's tip", got)
			}
			if got := w.runsTo("POST", "pulls"); len(got) != 1 || got[0].body["head"] != "release-notes-fold/2026.12.1" || got[0].body["base"] != "main" {
				t.Fatalf("PR writes = %+v", got)
			}
			if got := w.callsTo("issues/56/labels"); len(got) != 1 {
				t.Fatalf("label writes = %q", got)
			}
			if !slices.Equal(w.merges, []string{"56 " + foldCommit}) {
				t.Fatalf("merges = %q", w.merges)
			}

			// A rerun finds the PR, opens no second one, keeps auto-merge on,
			// and does not comment again.
			w.f.pages[repoPrefix+"issues/60/comments?per_page=100"] = []any{[]any{map[string]any{"body": "Closing: v2026.12.1 will not ship, so main does not need its notes moved out of next.md."}}}
			w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 60, "state": "open"}}}
			w.runs, w.calls, w.merges = nil, nil, nil
			if _, err := w.fold(true); err != nil || len(w.runsTo("POST", "pulls")) != 0 || len(w.runsTo("POST", "git/commits")) != 0 || len(w.merges) != 1 || len(w.callsTo("issues/60/comments")) != 0 {
				t.Fatalf("rerun = %v, runs %+v, calls %q", err, w.runs, w.calls)
			}
		})
	}
}

func TestFoldNotesBackStaleBranch(t *testing.T) {
	// A fold branch left on an older tip of main would merge stale content,
	// and it cannot be advanced, so it is refused.
	w := newFoldWorld(t, "")
	w.foldHead, w.foldParents = foldCommit, []string{movedMain}
	w.f.pages[foldBranchRefs] = []any{[]any{map[string]any{"ref": "refs/heads/release-notes-fold/2026.12.1", "object": map[string]string{"sha": foldCommit, "type": "commit"}}}}

	_, err := w.fold(true)
	assertErrorContains(t, err, "release-notes-fold/2026.12.1 is not one commit on "+cutCommit, "delete it and rerun")
	if len(w.runsTo("POST", "pulls")) != 0 {
		t.Fatalf("runs = %+v", w.runs)
	}
}

func TestFoldNotesBackNothingToFold(t *testing.T) {
	// A notes PR closed unmerged leaves main without the version file;
	// nothing needs to come back. The same holds once a fold PR has merged.
	for _, merged := range []string{"", "2026-12-02T00:00:00Z"} {
		w := newFoldWorld(t, "")
		w.f.responses[cutVersionNotes] = &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
		delete(w.f.raw, cutVersionNotes)
		w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 60, "state": "closed", "merged_at": merged}}}

		out, err := w.fold(true)
		if err != nil || out != "" || w.writes() != 0 {
			t.Fatalf("fold = %q, %v, runs %+v, calls %q", out, err, w.runs, w.calls)
		}
	}
}

func TestFoldNotesBackPreview(t *testing.T) {
	w := newFoldWorld(t, "")
	w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 60, "state": "open"}}}

	out, err := w.fold(false)
	if err != nil || w.writes() != 0 ||
		out != "Would close notes PR #60.\nWould open a PR that restores docs/releases/2026.12.1.md to docs/releases/next.md.\n" {
		t.Fatalf("preview = %q, %v, runs %+v, calls %q", out, err, w.runs, w.calls)
	}
}

func mustVersion(t *testing.T, value string) releaseversion.Version {
	v, err := releaseversion.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
