package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The description of a pull request, and the squash commit message GitHub
// writes for it: rewrapped, under the title and number.
const (
	oldBody = "The merge queue keeps the text of the commit it built, so this paragraph is long enough for GitHub to wrap it.\n\nRelease-Note: skip\n"
	oldText = "queue: report stale text (#7)\n\nThe merge queue keeps the text of the commit it built, so this paragraph\nis long enough for GitHub to wrap it.\n\nRelease-Note: skip"
	newBody = "The merge queue keeps the text of the commit it built, so this corrected paragraph is long enough for GitHub to wrap it.\n\nRelease-Note: skip\n"
	newText = "queue: report stale text (#7)\n\nThe merge queue keeps the text of the commit it built, so this corrected\nparagraph is long enough for GitHub to wrap it.\n\nRelease-Note: skip"
	title   = "queue: report stale text"
)

// queuedText is a queued pull request's title and description, and the message
// of the commit the queue built for it, empty while it has built none.
type queuedText struct {
	title, body, commit string
}

func (q queuedText) headCommit(t *testing.T) string {
	if q.commit == "" {
		return "null"
	}
	return `{"message": ` + quoteJSON(t, q.commit) + `}`
}

func quoteJSON(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var staleReport = regexp.MustCompile(`^#(\d+) queued squash commit lacks the current title or description`)

// staleNumber returns the pull request a line reports as stale, after checking
// that the line gives both commands that rebuild its commit.
func staleNumber(t *testing.T, line string) (int, bool) {
	t.Helper()
	report := staleReport.FindStringSubmatch(line)
	if report == nil {
		return 0, false
	}
	for _, remedy := range []string{"dequeuePullRequest", "-f id=PR_" + report[1] + " ", "katl-queue enqueue " + report[1]} {
		if !strings.Contains(line, remedy) {
			t.Errorf("report lacks %q: %s", remedy, line)
		}
	}
	n, err := strconv.Atoi(report[1])
	if err != nil {
		t.Fatal(err)
	}
	return n, true
}

func TestFollowReportsStaleQueuedText(t *testing.T) {
	queued := func(q queuedText, removed bool) string {
		removal := ""
		if removed {
			removal = `{"createdAt": "2026-11-29T20:14:00Z", "reason": "manual"}`
		}
		enqueued := `{"position": 1, "state": "AWAITING_CHECKS", "headCommit": ` + q.headCommit(t) + `}`
		return `{"number": 7, "id": "PR_7", "state": "OPEN", "title": ` + quoteJSON(t, q.title) + `, "body": ` + quoteJSON(t, q.body) + `,
		  "mergeQueueEntry": ` + enqueued + `, "timelineItems": {"nodes": [` + removal + `]}}`
	}
	merged := `{"number": 7, "id": "PR_7", "state": "MERGED", "merged": true, "title": "a later title", "body": "a later description",
	  "mergeCommit": {"oid": "0764c7400000"}, "timelineItems": {"nodes": []}}`

	tests := []struct {
		name  string
		polls []string
		want  []string
	}{
		{
			name: "edits while watched",
			polls: []string{
				queued(queuedText{title, oldBody, ""}, false),
				// An edit before the queue builds the commit reaches it.
				queued(queuedText{title, newBody, ""}, false),
				queued(queuedText{title, newBody, newText}, false),
				// An edit after that does not.
				queued(queuedText{title, oldBody, newText}, false),
				queued(queuedText{title, oldBody, newText}, false),
				// Enqueuing again builds the commit from the edit.
				queued(queuedText{title, oldBody, oldText}, true),
				queued(queuedText{"queue: a new title", oldBody, oldText}, true),
				merged,
			},
			want: []string{
				"poll", "#7 AWAITING_CHECKS at position 1",
				"poll",
				"poll",
				"poll", "report #7",
				"poll",
				"poll", "#7 removed from the queue: manual",
				"poll", "report #7",
				"poll", "#7 merged as 0764c7400000",
			},
		},
		{
			name:  "stale before the watch started",
			polls: []string{queued(queuedText{title, newBody, oldText}, false), merged},
			want: []string{
				"poll", "#7 AWAITING_CHECKS at position 1", "report #7",
				"poll", "#7 merged as 0764c7400000",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			polls := tt.polls
			poll := func(context.Context, []int) (map[int]prResponse, error) {
				if len(polls) == 0 {
					return nil, context.Canceled
				}
				fmt.Fprintln(&out, "00:00:00 poll")
				var resp struct {
					Repository map[string]*prResponse `json:"repository"`
				}
				if err := decodeGraphQL([]byte(`{"data": {"repository": {"pr7": `+polls[0]+`}}}`), &resp); err != nil {
					t.Fatal(err)
				}
				polls = polls[1:]
				return prsByNumber(resp.Repository, []int{7})
			}

			if err := follow(t.Context(), []int{7}, poll, nil, nil, 0, &out, &errOut); err != nil {
				t.Fatalf("follow() error = %v, stderr:\n%s", err, &errOut)
			}

			var got []string
			for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
				_, line, _ = strings.Cut(line, " ")
				if n, ok := staleNumber(t, line); ok {
					line = fmt.Sprintf("report #%d", n)
				}
				got = append(got, line)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("follow() printed:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestStatusReportsStaleQueuedText(t *testing.T) {
	const coAuthor = "Co-authored-by: Build Bot <1234567+build-bot[bot]@users.noreply.github.com>"
	// Each text is the description and the commit message after its title line.
	tests := []struct {
		name         string
		body, commit string
		subject      string
		stale        bool
	}{
		{name: "no commit yet", body: "a description"},
		{name: "rewrapped", body: oldBody, commit: strings.SplitN(oldText, "\n", 2)[1], subject: title},
		{name: "web editor line endings", body: "one\r\n\r\ntwo\r\n", commit: "\none\n\ntwo", subject: title},
		{name: "co-author added", body: "a description", commit: "\na description\n\n" + coAuthor, subject: title},
		{name: "ruled off co-author added", body: "a description", commit: "\na description\n\n---------\n\n" + coAuthor, subject: title},
		{name: "empty description", subject: title},
		{name: "reworded", body: "a better description", commit: "\na description", subject: title, stale: true},
		{name: "extended", body: "a description\n\nMore.", commit: "\na description", subject: title, stale: true},
		{name: "shortened", body: "a description", commit: "\na description\n\nMore.", subject: title, stale: true},
		{name: "added to an empty description", body: "a description", subject: title, stale: true},
		{name: "retitled", body: "a description", commit: "\na description", subject: "queue: the old title", stale: true},
	}

	var entries []string
	var want []int
	for i, tt := range tests {
		n := i + 1
		var message string
		if tt.subject != "" {
			message = fmt.Sprintf("%s (#%d)\n%s", tt.subject, n, tt.commit)
		}
		q := queuedText{title, tt.body, message}
		entries = append(entries, fmt.Sprintf(`{"position": %d, "state": "QUEUED", "headCommit": %s,
		  "pullRequest": {"id": "PR_%d", "number": %d, "title": %s, "body": %s}}`,
			n, q.headCommit(t), n, n, quoteJSON(t, q.title), quoteJSON(t, q.body)))
		if tt.stale {
			want = append(want, n)
		}
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.json")
	raw := `{"data": {"repository": {"defaultBranchRef": {"name": "main", "target": {"oid": "5500c3e330f3"}},
	  "mergeQueue": {"entries": {"nodes": [` + strings.Join(entries, ",") + `]}},
	  "pullRequests": {"pageInfo": {"hasNextPage": false}, "nodes": []}}}}`
	if err := os.WriteFile(snapshot, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeGHCases(t, `
  *'defaultBranchRef'*) cat '`+snapshot+`' ;;`)

	var out bytes.Buffer
	if err := status(t.Context(), newGH(), &out); err != nil {
		t.Fatal(err)
	}

	var got []int
	for _, line := range strings.Split(out.String(), "\n") {
		if n, ok := staleNumber(t, line); ok {
			got = append(got, n)
		}
	}
	if !slices.Equal(got, want) {
		var names []string
		for _, n := range got {
			names = append(names, tests[n-1].name)
		}
		t.Errorf("status() reported %v %q, want %v; output:\n%s", got, names, want, &out)
	}
}
