package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

const (
	cutIssues  = repoPrefix + "issues?milestone=7&state=open&per_page=100"
	cutResume  = "scripts/katl-release cut 2026.12.1 " + cutCommit + " to resume"
	nextNumber = 8
)

type cycleItem struct {
	number    int
	pr        bool
	blocker   bool
	milestone int
}

// cycleWorld is a repository with a cut release branch and a milestone
// store that follows GitHub's writes.
type cycleWorld struct {
	t          *testing.T
	f          *fakeGitHub
	milestones map[int]map[string]string
	items      []*cycleItem
	// writes records every write as "METHOD endpoint fields".
	writes []string
	// failCreate fails the next milestone creation.
	failCreate bool
	// emptyListings is how many listings of a renamed milestone lack its
	// items, as GitHub's can.
	emptyListings int
	// blankRenamed makes both the listing and the count of a renamed
	// milestone report no items.
	blankRenamed bool
}

func newCycleWorld(t *testing.T) *cycleWorld {
	w := &cycleWorld{t: t, f: cutWorld(t), milestones: map[int]map[string]string{
		7: {"title": "next-release", "state": "open"},
	}}
	w.f.cutBranch(cutCommit)
	w.items = []*cycleItem{
		{number: 30, milestone: 7},
		{number: 31, milestone: 7, pr: true},
		{number: 32, milestone: 7, blocker: true},
		{number: 33, milestone: 3},
		{number: 34, milestone: 7, pr: true},
	}
	// #34 is the notes PR.
	w.f.pages[notesPulls] = []any{[]any{map[string]any{"number": 34, "state": "open"}}}
	return w
}

func (w *cycleWorld) read(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
	switch {
	case endpoint == cutMilestones:
		var list []map[string]any
		for number := range w.milestones {
			m := w.milestones[number]
			list = append(list, map[string]any{"number": number, "title": m["title"], "state": m["state"], "description": m["description"]})
		}
		slices.SortFunc(list, func(a, b map[string]any) int { return a["number"].(int) - b["number"].(int) })
		return json.Marshal([]any{list})
	case strings.HasPrefix(endpoint, repoPrefix+"milestones/"):
		number, _ := strconv.Atoi(strings.TrimPrefix(endpoint, repoPrefix+"milestones/"))
		open := 0
		for _, item := range w.items {
			if item.milestone == number && !(w.blankRenamed && w.milestones[number]["title"] == "v2026.12.1") {
				open++
			}
		}
		m := w.milestones[number]
		return json.Marshal(map[string]any{"number": number, "title": m["title"], "open_issues": open})
	case strings.HasPrefix(endpoint, repoPrefix+"issues?milestone="):
		number, _, _ := strings.Cut(strings.TrimPrefix(endpoint, repoPrefix+"issues?milestone="), "&")
		milestone, _ := strconv.Atoi(number)
		list := []any{}
		if w.milestones[milestone]["title"] == "v2026.12.1" && w.emptyListings > 0 {
			w.emptyListings--
			return json.Marshal([]any{list})
		}
		for _, item := range w.items {
			if item.milestone != milestone || w.blankRenamed && w.milestones[milestone]["title"] == "v2026.12.1" {
				continue
			}
			value := map[string]any{"number": item.number, "state": "open", "labels": []any{map[string]string{"name": "area: release"}}}
			if item.blocker {
				value["labels"] = []any{map[string]string{"name": "release-blocker"}}
			}
			if item.pr {
				value["pull_request"] = map[string]any{}
			}
			list = append(list, value)
		}
		return json.Marshal([]any{list})
	}
	return w.f.read(ctx, endpoint, paginate, accept)
}

func (w *cycleWorld) write(name string, args ...string) ([]byte, error) {
	if name != "gh" || len(args) < 4 || args[0] != "api" || args[1] != "--method" {
		w.t.Fatalf("unexpected command %s %q", name, args)
	}
	method, endpoint, fields := args[2], strings.TrimPrefix(args[3], repoPrefix), args[4:]
	w.writes = append(w.writes, method+" "+endpoint+" "+strings.Join(fields, " "))
	switch {
	case method == "PATCH" && strings.HasPrefix(endpoint, "milestones/"):
		number, _ := strconv.Atoi(strings.TrimPrefix(endpoint, "milestones/"))
		for i := 0; i+1 < len(fields); i += 2 {
			key, value, _ := strings.Cut(fields[i+1], "=")
			w.milestones[number][key] = value
		}
	case method == "POST" && endpoint == "milestones":
		if w.failCreate {
			w.failCreate = false
			return nil, errors.New("gh: Validation Failed (HTTP 422)")
		}
		w.milestones[nextNumber] = map[string]string{"title": "next-release", "state": "open", "description": fields[3]}
		return []byte(fmt.Sprintf(`{"number":%d,"title":"next-release"}`, nextNumber)), nil
	case method == "PATCH" && strings.HasPrefix(endpoint, "issues/"):
		number, _ := strconv.Atoi(strings.TrimPrefix(endpoint, "issues/"))
		milestone, _ := strconv.Atoi(strings.TrimPrefix(fields[1], "milestone="))
		for _, item := range w.items {
			if item.number == number {
				item.milestone = milestone
			}
		}
	default:
		w.t.Fatalf("unexpected write %s %s %q", method, endpoint, fields)
	}
	return nil, nil
}

func (w *cycleWorld) cut(command string) (string, error) {
	r := newTestReader(w.f)
	r.read = w.read
	var out strings.Builder
	err := cut(context.Background(), []string{command, cutVersion, cutCommit}, &out, io.Discard, r, w.write)
	return out.String(), err
}

func (w *cycleWorld) milestoneOf(number int) int {
	for _, item := range w.items {
		if item.number == number {
			return item.milestone
		}
	}
	return 0
}

func TestCutRotatesMilestone(t *testing.T) {
	// A move without the label check strands blockers in the wrong release.
	// Renaming a copy instead of the milestone, or moving every item, loses
	// the history that links an item to its release.
	w := newCycleWorld(t)

	out, err := w.cut("cut")
	want := "Source: " + cutCommit + "\nrelease/2026.12.1 is already cut at " + cutCommit + ".\n" +
		"Renamed next-release to v2026.12.1.\nCreated next-release.\n" +
		"Moved issue #30 to next-release.\nMoved PR #31 to next-release.\n"
	if err != nil || out != want {
		t.Fatalf("cut = %q, %v", out, err)
	}
	if got := w.milestones[7]["title"]; got != "v2026.12.1" || w.milestones[7]["state"] != "open" {
		t.Errorf("milestone 7 = %v, want the renamed open milestone", w.milestones[7])
	}
	if got := w.milestones[nextNumber]; got["title"] != "next-release" || got["description"] != "description=Work for the next release." {
		t.Errorf("new milestone = %v", got)
	}
	for number, milestone := range map[int]int{30: nextNumber, 31: nextNumber, 32: 7, 33: 3, 34: 7} {
		if got := w.milestoneOf(number); got != milestone {
			t.Errorf("#%d milestone = %d, want %d", number, got, milestone)
		}
	}

	// A rerun finds the rotation complete and writes nothing.
	before := len(w.writes)
	if _, err := w.cut("cut"); err != nil || len(w.writes) != before {
		t.Fatalf("rerun = %v, %d new writes %q", err, len(w.writes)-before, w.writes[before:])
	}

	// Work added to the release after the rotation belongs to it, so a
	// repeat cut leaves it, and the notes PR stays too.
	w.items = append(w.items, &cycleItem{number: 35, milestone: 7})
	before = len(w.writes)
	out, err = w.cut("cut")
	if err != nil || !strings.Contains(out, "v2026.12.1 is already rotated.") || len(w.writes) != before || w.milestoneOf(35) != 7 || w.milestoneOf(34) != 7 {
		t.Fatalf("rerun = %q, %v, #35 in %d, #34 in %d, writes %q", out, err, w.milestoneOf(35), w.milestoneOf(34), w.writes[before:])
	}
}

func TestCutRotationWithIncompleteListing(t *testing.T) {
	// GitHub can list no items in a milestone it has just renamed. Taking
	// that for an empty milestone records the rotation without moving
	// anything, and no rerun repairs it.
	synctest.Test(t, func(t *testing.T) {
		w := newCycleWorld(t)
		w.emptyListings = 1 << 30

		_, err := w.cut("cut")
		assertErrorContains(t, err, "lists 0 open items in v2026.12.1 but counts 4", cutResume)
		if got := w.milestones[7]["description"]; !strings.HasSuffix(got, rotationStarted) || w.milestoneOf(30) != 7 {
			t.Fatalf("description = %q, #30 in %d, want an unfinished rotation", got, w.milestoneOf(30))
		}

		w.emptyListings = 2
		if _, err := w.cut("cut"); err != nil {
			t.Fatal(err)
		}
		if got := w.milestones[7]["description"]; got != rotationDone || w.milestoneOf(30) != nextNumber || w.milestoneOf(31) != nextNumber {
			t.Fatalf("description = %q, #30 in %d, #31 in %d, want a finished rotation", got, w.milestoneOf(30), w.milestoneOf(31))
		}
	})
}

func TestCutRotationWithBlankRenamedMilestone(t *testing.T) {
	// A renamed milestone's listing and count can agree on no items. Reading
	// the work only after the rename records a rotation that moved nothing.
	w := newCycleWorld(t)
	w.blankRenamed = true

	if _, err := w.cut("cut"); err != nil {
		t.Fatal(err)
	}
	if got := w.milestones[7]["description"]; got != rotationDone {
		t.Errorf("description = %q, want a finished rotation", got)
	}
	for number, milestone := range map[int]int{30: nextNumber, 31: nextNumber, 32: 7} {
		if got := w.milestoneOf(number); got != milestone {
			t.Errorf("#%d milestone = %d, want %d", number, got, milestone)
		}
	}
}

func TestCutRotationResumes(t *testing.T) {
	// A crash between the rename and the creation leaves no next-release.
	// A rerun that renames again, or creates a second one, breaks the cycle.
	w := newCycleWorld(t)
	w.failCreate = true

	_, err := w.cut("cut")
	assertErrorContains(t, err, "create next-release", cutResume)
	if w.milestones[7]["title"] != "v2026.12.1" || len(w.milestones) != 1 || w.milestoneOf(30) != 7 {
		t.Fatalf("after the crash: milestones %v, #30 in %d", w.milestones, w.milestoneOf(30))
	}

	w.writes = nil
	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "Created next-release.") || strings.Contains(out, "Renamed") {
		t.Fatalf("resume = %q, %v", out, err)
	}
	if len(w.milestones) != 2 || w.milestoneOf(30) != nextNumber || w.milestoneOf(32) != 7 {
		t.Fatalf("after the resume: milestones %v, #30 in %d, #32 in %d", w.milestones, w.milestoneOf(30), w.milestoneOf(32))
	}
	for _, write := range w.writes {
		if strings.Contains(write, "title=v2026.12.1") {
			t.Errorf("resume renamed again: %q", w.writes)
		}
	}
}

func TestCutRotationResumesAfterPartialMoves(t *testing.T) {
	// Moves interrupted by a failure continue from what remains.
	w := newCycleWorld(t)
	moves := 0
	failing := w.write
	w.f.failures = map[string][]error{}
	call := func(name string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "issues/31") && moves == 0 {
			moves++
			return nil, &apiError{status: 422, text: "gh: Validation Failed (HTTP 422)"}
		}
		return failing(name, args...)
	}
	r := newTestReader(w.f)
	r.read = w.read
	err := cut(context.Background(), []string{"cut", cutVersion, cutCommit}, io.Discard, io.Discard, r, call)
	assertErrorContains(t, err, "move PR #31", cutResume)

	out, err := w.cut("cut")
	if err != nil || out != "Source: "+cutCommit+"\nrelease/2026.12.1 is already cut at "+cutCommit+".\nMoved PR #31 to next-release.\n" {
		t.Fatalf("resume = %q, %v", out, err)
	}
}

func TestCutRotationKeepsBothMilestones(t *testing.T) {
	// When both exist the cut must not rename the open next-release over
	// the cut version's milestone.
	w := newCycleWorld(t)
	w.milestones[7]["title"] = "v2026.12.1"
	w.milestones[7]["description"] = rotationStarted
	w.milestones[nextNumber] = map[string]string{"title": "next-release", "state": "open"}

	if _, err := w.cut("cut"); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(w.writes, func(s string) bool {
		return strings.Contains(s, "title=") || strings.HasPrefix(s, "POST milestones")
	}) {
		t.Errorf("writes = %q, want only item moves", w.writes)
	}
	if w.milestoneOf(30) != nextNumber || w.milestoneOf(32) != 7 {
		t.Errorf("#30 in %d, #32 in %d", w.milestoneOf(30), w.milestoneOf(32))
	}
}

func TestCutRotationSurvivesReplacedDescription(t *testing.T) {
	// The Planner can replace a milestone description after the rotation.
	// Without the record, the tool cannot tell finished from unstarted, so
	// moving anything would take frozen release work away. It must refuse,
	// say what to do, and leave every item where it is.
	w := newCycleWorld(t)
	if _, err := w.cut("cut"); err != nil {
		t.Fatal(err)
	}
	w.milestones[7]["description"] = "Scope for the release."
	w.items = append(w.items, &cycleItem{number: 35, milestone: 7})
	w.writes = nil

	_, err := w.cut("cut")
	assertErrorContains(t, err, `add the line "Rotation: open work moved to next-release."`, cutResume)
	if len(w.writes) != 0 || w.milestoneOf(35) != 7 || w.milestoneOf(34) != 7 || w.milestoneOf(32) != 7 {
		t.Fatalf("writes %q, #35 in %d, #34 in %d", w.writes, w.milestoneOf(35), w.milestoneOf(34))
	}

	// Following the instruction resumes the cut without moving anything.
	w.milestones[7]["description"] += "\n\n" + rotationDone
	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "already rotated") || len(w.writes) != 0 || w.milestoneOf(35) != 7 {
		t.Fatalf("cut = %q, %v, writes %q", out, err, w.writes)
	}
}

func TestCutRotationRecordsBeforeMoving(t *testing.T) {
	// The record of an unfinished rotation is written with the rename, so a
	// crash after the first move resumes instead of being refused.
	w := newCycleWorld(t)
	if _, err := w.cut("cut"); err != nil {
		t.Fatal(err)
	}
	if got := w.milestones[7]["description"]; !strings.Contains(got, rotationDone) || strings.Contains(got, rotationStarted) {
		t.Fatalf("description = %q, want the finished record only", got)
	}
	if !strings.Contains(w.writes[0], "title=v2026.12.1 -f description="+rotationStarted) {
		t.Fatalf("first write = %q, want the rename with the started record", w.writes[0])
	}
}

func TestCutClosedMilestoneIsLeftAlone(t *testing.T) {
	// A cut repeated after the release closed its milestone must not move
	// the new cycle's work.
	w := newCycleWorld(t)
	w.milestones[7] = map[string]string{"title": "v2026.12.1", "state": "closed"}
	w.milestones[nextNumber] = map[string]string{"title": "next-release", "state": "open"}
	w.items[0].milestone = 7

	out, err := w.cut("cut")
	if err != nil || !strings.Contains(out, "v2026.12.1 is closed") || len(w.writes) != 0 {
		t.Fatalf("cut = %q, %v, writes %q", out, err, w.writes)
	}
}

func TestCutRotationNeedsNextRelease(t *testing.T) {
	w := newCycleWorld(t)
	delete(w.milestones, 7)

	_, err := w.cut("cut")
	assertErrorContains(t, err, "neither v2026.12.1 nor next-release exists", "create the milestone next-release", cutResume)
	if len(w.writes) != 0 {
		t.Fatalf("writes = %q", w.writes)
	}
}

func TestCutBranchLeavesMilestones(t *testing.T) {
	// The workflow's token cannot edit milestones, and the local cut owns
	// the rotation.
	w := newCycleWorld(t)

	out, err := w.cut("cut-branch")
	if err != nil || len(w.writes) != 0 || strings.Contains(out, "Renamed") {
		t.Fatalf("cut-branch = %q, %v, writes %q", out, err, w.writes)
	}
}

// closeWorld is the 2026.12.1 milestone, with the release published and
// no open work.
type closeWorld struct {
	t         *testing.T
	f         *fakeGitHub
	state     string
	published bool
	open      []map[string]any
	writes    []string
	// unlisted counts open items that the listing lacks.
	unlisted int
	// files holds the version's notes at a commit; a missing commit has none.
	files map[string]string
}

func (w *closeWorld) run(options ...string) (string, error) {
	r := newTestReader(w.f)
	r.read = func(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
		switch endpoint {
		case repoPrefix + "releases?per_page=100":
			if w.published {
				return json.Marshal([]any{[]any{map[string]any{"id": 5, "tag_name": "v2026.12.1"}}})
			}
			return json.Marshal([]any{[]any{map[string]any{"id": 5, "tag_name": "v2026.12.1", "draft": true}}})
		case cutMilestones:
			return json.Marshal([]any{[]any{map[string]any{"number": 7, "title": "v2026.12.1", "state": w.state}}})
		case repoPrefix + "milestones/7":
			return json.Marshal(map[string]any{"number": 7, "title": "v2026.12.1", "open_issues": len(w.open) + w.unlisted})
		case cutIssues:
			return json.Marshal([]any{w.open})
		}
		if commit, ok := strings.CutPrefix(endpoint, repoPrefix+"contents/"+notesVersion+"?ref="); ok {
			if content, ok := w.files[commit]; ok {
				return []byte(content), nil
			}
			return nil, &apiError{status: 404, text: "gh: Not Found (HTTP 404)"}
		}
		return w.f.read(ctx, endpoint, paginate, accept)
	}
	var out strings.Builder
	err := closeMilestone(context.Background(), append(options, "2026.12.1"), &out, r, func(_ context.Context, name string, args ...string) ([]byte, error) {
		w.writes = append(w.writes, strings.Join(args, " "))
		if args[3] != repoPrefix+"milestones/7" || args[4] != "-f" || args[5] != "state=closed" {
			w.t.Fatalf("unexpected write %s %q", name, args)
		}
		w.state = "closed"
		return nil, nil
	})
	return out.String(), err
}

func TestMilestoneFollowUpWaitsUntilReady(t *testing.T) {
	// Publication can arrive before the baseline PR merges, and its merge
	// can arrive before another item is cleared. Neither should close the
	// milestone. The next event once all conditions hold closes it once.
	f := baselineWorld(t, "v2026.12.0", restRelease{ID: 5, TagName: baselineTagForTest})
	f.cutBranch(movedMain)
	w := &closeWorld{t: t, f: f, state: "open", published: true}

	checkPending := func(want string) {
		t.Helper()
		out, err := w.run("--if-ready")
		if err != nil || !strings.Contains(out, want) || w.state != "open" || len(w.writes) != 0 {
			t.Fatalf("follow-up = %q, %v, state %s, writes %v", out, err, w.state, w.writes)
		}
	}

	checkPending("Wait for it to reach v2026.12.1")
	f.raw[mainPinPath] = []byte("v2026.12.2\n")
	w.open = []map[string]any{{"number": 42, "state": "open", "title": "finish tag verification"}}
	checkPending("still has open work")
	w.open = nil
	w.files = map[string]string{movedMain: guidance}
	checkPending("main does not have docs/releases/2026.12.1.md")

	w.files[cutCommit] = guidance
	for range 2 {
		if _, err := w.run("--if-ready"); err != nil {
			t.Fatal(err)
		}
	}
	if w.state != "closed" || len(w.writes) != 1 {
		t.Fatalf("final state %s, writes %v", w.state, w.writes)
	}
}

func TestCloseMilestone(t *testing.T) {
	// Closing before publication, or with open work, hides unfinished work
	// behind a closed milestone.
	newWorld := func(t *testing.T) *closeWorld {
		return &closeWorld{t: t, f: cutWorld(t), state: "open", published: true}
	}

	w := newWorld(t)
	w.published = false
	_, err := w.run()
	assertErrorContains(t, err, "v2026.12.1 is not published")
	if len(w.writes) != 0 {
		t.Fatalf("writes = %q", w.writes)
	}

	w = newWorld(t)
	w.open = []map[string]any{
		{"number": 41, "state": "open", "title": "Fix the thing"},
		{"number": 42, "state": "open", "title": "Add the other", "pull_request": map[string]any{}},
	}
	_, err = w.run()
	assertErrorContains(t, err, `issue #41 "Fix the thing"`, `PR #42 "Add the other"`)
	if len(w.writes) != 0 || w.state != "open" {
		t.Fatalf("writes = %q, state = %s", w.writes, w.state)
	}

	// An open item that GitHub's listing lacks still keeps it open.
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.unlisted = 1
		_, err := w.run()
		assertErrorContains(t, err, "lists 0 open items in v2026.12.1 but counts 1")
		if len(w.writes) != 0 {
			t.Fatalf("writes = %q", w.writes)
		}
	})

	w = newWorld(t)
	out, err := w.run()
	if err != nil || out != "Closed v2026.12.1.\n" || w.state != "closed" {
		t.Fatalf("close = %q, %v, state = %s", out, err, w.state)
	}
	out, err = w.run()
	if err != nil || out != "v2026.12.1 is already closed.\n" || len(w.writes) != 1 {
		t.Fatalf("repeat = %q, %v, %d writes", out, err, len(w.writes))
	}
}

func TestCloseMilestoneNeedsNotesOnMain(t *testing.T) {
	// A closed milestone must mean main has the notes the release carries,
	// judged from main's content: a merged PR whose content was reverted does
	// not count, and a missing PR does not matter once main has the notes.
	for _, tc := range []struct {
		name        string
		branchNotes string
		mainNotes   string
		want        string
	}{
		{"release without notes", "", "", ""},
		{"notes on main", guidance, guidance, ""},
		{"notes missing on main", guidance, "", "main does not have docs/releases/2026.12.1.md from release/2026.12.1"},
		{"other notes on main", guidance, "other\n", "main does not have docs/releases/2026.12.1.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &closeWorld{t: t, f: cutWorld(t), state: "open", published: true}
			w.f.cutBranch(cutCommit)
			w.f.pages[mainRefs] = []any{[]any{map[string]any{"ref": "refs/heads/main", "object": map[string]string{"sha": movedMain, "type": "commit"}}}}
			w.files = map[string]string{}
			if tc.branchNotes != "" {
				w.files[cutCommit] = tc.branchNotes
			}
			if tc.mainNotes != "" {
				w.files[movedMain] = tc.mainNotes
			}

			_, err := w.run()
			if tc.want == "" {
				if err != nil || w.state != "closed" {
					t.Fatalf("close = %v, state %s", err, w.state)
				}
				return
			}
			assertErrorContains(t, err, tc.want, "scripts/katl-release cut 2026.12.1")
			if len(w.writes) != 0 {
				t.Fatalf("writes = %q", w.writes)
			}
		})
	}
}

func TestCloseMilestoneMissing(t *testing.T) {
	w := &closeWorld{t: t, f: cutWorld(t), state: "open", published: true}
	w.f.pages[cutMilestones] = []any{[]any{}}
	r := newTestReader(w.f)
	r.read = func(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
		if endpoint == repoPrefix+"releases?per_page=100" {
			return []byte(`[[{"id":5,"tag_name":"v2026.12.1"}]]`), nil
		}
		return w.f.read(ctx, endpoint, paginate, accept)
	}
	err := closeMilestone(context.Background(), []string{"2026.12.1"}, io.Discard, r, nil)
	assertErrorContains(t, err, "expected one milestone named v2026.12.1")
}
