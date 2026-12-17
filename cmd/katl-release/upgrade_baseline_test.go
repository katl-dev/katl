package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	baselineTagForTest = "v2026.12.1"
	mainPinPath        = repoPrefix + "contents/" + upgradeBaselineFile + "?ref=" + cutCommit
)

func baselineWorld(t *testing.T, pin string, release restRelease) *fakeGitHub {
	t.Helper()
	f := cutWorld(t)
	f.pages[mainRefs] = []any{[]any{map[string]any{"ref": "refs/heads/main", "object": map[string]string{"sha": cutCommit, "type": "commit"}}}}
	f.pages[repoPrefix+"releases?per_page=100"] = []any{[]restRelease{release}}
	f.raw = map[string][]byte{mainPinPath: []byte(pin + "\n")}
	return f
}

func TestProposeUpgradeBaselineGuards(t *testing.T) {
	for _, tc := range []struct {
		name, tag, pin string
		draft, pre     bool
		wantError      string
	}{
		{name: "candidate", tag: "v2026.12.1-rc.1", wantError: "must be a final KatlOS release tag"},
		{name: "draft", tag: baselineTagForTest, draft: true, wantError: "not a published final release"},
		{name: "prerelease flag on final tag", tag: baselineTagForTest, pre: true, wantError: "not a published final release"},
		{name: "already pinned", tag: baselineTagForTest, pin: baselineTagForTest},
		{name: "newer patch already pinned", tag: baselineTagForTest, pin: "v2026.12.10"},
		{name: "newer year already pinned", tag: baselineTagForTest, pin: "v2027.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := baselineWorld(t, tc.pin, restRelease{ID: 5, TagName: tc.tag, Draft: tc.draft, Prerelease: tc.pre})
			r := newTestReader(f)
			r.gh = func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				return noGitHubWrite(t)("gh", args...)
			}
			err := proposeUpgradeBaseline(t.Context(), []string{tc.tag}, io.Discard, r, func(_ context.Context, name string, args ...string) ([]byte, error) {
				return noGitHubWrite(t)(name, args...)
			})
			if tc.wantError != "" {
				assertErrorContains(t, err, tc.wantError)
			} else if err != nil {
				t.Fatalf("proposal: %v", err)
			}
		})
	}
}

func TestProposeUpgradeBaselineResumes(t *testing.T) {
	// A PR creation failure can leave its branch behind. Reruns must reuse
	// that commit and, once the PR exists, leave its head and CI intact.
	const branch = "automation/upgrade-baseline-2026.12.1"
	const branchRefs = repoPrefix + "git/matching-refs/heads/" + branch + "?per_page=100"
	const pulls = repoPrefix + "pulls?head=katl-dev:" + branch + "&base=main&state=all&per_page=100"

	f := baselineWorld(t, "v2026.12.0", restRelease{ID: 5, TagName: baselineTagForTest})
	f.pages[branchRefs] = []any{[]any{}}
	f.pages[pulls] = []any{[]any{}}
	f.pages[cutMilestones] = []any{[]any{map[string]any{"number": 7, "title": baselineTagForTest, "state": "open"}}}
	r := newTestReader(f)

	var changedFiles []map[string]string
	var pr map[string]string
	var writes []string
	failOpen := true
	r.gh = func(_ context.Context, input []byte, args ...string) ([]byte, error) {
		method, endpoint := args[2], args[3]
		switch method + " " + strings.TrimPrefix(endpoint, repoPrefix) {
		case "GET git/commits/" + cutCommit:
			return []byte(`{"tree":{"sha":"main-tree"}}`), nil
		case "POST git/trees":
			var tree struct {
				Base string `json:"base_tree"`
				Tree []map[string]string
			}
			if err := json.Unmarshal(input, &tree); err != nil || tree.Base != "main-tree" {
				t.Fatalf("tree on main: %s, %v", input, err)
			}
			changedFiles = tree.Tree
			writes = append(writes, "tree")
			return []byte(`{"sha":"baseline-tree"}`), nil
		case "POST git/commits":
			writes = append(writes, "commit")
			return json.Marshal(map[string]string{"sha": movedMain})
		case "POST git/refs":
			var ref map[string]string
			if err := json.Unmarshal(input, &ref); err != nil || ref["ref"] != "refs/heads/"+branch || ref["sha"] != movedMain {
				t.Fatalf("create proposal ref: %s, %v", input, err)
			}
			f.pages[branchRefs] = []any{[]any{map[string]any{"ref": ref["ref"], "object": map[string]string{"sha": movedMain, "type": "commit"}}}}
			writes = append(writes, "ref")
			return []byte(`{}`), nil
		case "POST pulls":
			if failOpen {
				failOpen = false
				return nil, errors.New("could not open proposal")
			}
			if err := json.Unmarshal(input, &pr); err != nil {
				t.Fatal(err)
			}
			open := map[string]any{"number": 8, "state": "open", "html_url": "https://github.com/katl-dev/katl/pull/8", "head": map[string]string{"sha": movedMain}}
			f.pages[pulls] = []any{[]any{open}}
			writes = append(writes, "pull")
			return json.Marshal(open)
		default:
			t.Fatalf("unexpected GitHub command %q", args)
			return nil, nil
		}
	}
	r.read = func(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
		if endpoint == repoPrefix+"contents/"+upgradeBaselineFile+"?ref="+movedMain {
			if len(changedFiles) != 1 {
				return nil, fmt.Errorf("missing proposal content: %v", changedFiles)
			}
			return []byte(changedFiles[0]["content"]), nil
		}
		return f.read(ctx, endpoint, paginate, accept)
	}
	write := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "api --method POST " + repoPrefix + "issues/8/labels -f labels[]=area: release":
		case "api --method PATCH " + repoPrefix + "issues/8 -F milestone=7":
			open := f.pages[pulls][0].([]any)[0].(map[string]any)
			open["milestone"] = map[string]int{"number": 7}
		default:
			t.Fatalf("unexpected write %s %q", name, args)
		}
		return nil, nil
	}
	run := func() error {
		return proposeUpgradeBaseline(t.Context(), []string{baselineTagForTest}, io.Discard, r, write)
	}

	assertErrorContains(t, run(), "could not open proposal")
	// An unfiltered retry would find the retargeted PR and take it as
	// evidence that main already has a proposal.
	f.pages[strings.Replace(pulls, "&base=main", "", 1)] = []any{[]any{map[string]any{
		"number": 9, "state": "closed", "merged_at": "2026-12-17T19:00:00Z",
		"base": map[string]string{"ref": "release/2026.12.1"},
	}}}
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	if len(changedFiles) != 1 || changedFiles[0]["path"] != upgradeBaselineFile || changedFiles[0]["content"] != baselineTagForTest+"\n" {
		t.Fatalf("proposal changed %v", changedFiles)
	}
	if pr["base"] != "main" || pr["head"] != branch || !strings.HasSuffix(pr["body"], "Release-Note: skip") {
		t.Fatalf("pull request = %v", pr)
	}
	if want := []string{"tree", "commit", "ref", "pull"}; !slices.Equal(writes, want) {
		t.Fatalf("writes = %v, want %v", writes, want)
	}
}
