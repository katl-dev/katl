package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// queuedEdit is a queued pull request as GitHub reports it. An empty time is
// one GitHub does not report.
type queuedEdit struct {
	enqueued, edited, renamed string
}

func (q queuedEdit) editFields() string {
	edited, renames := "null", ""
	if q.edited != "" {
		edited = `"` + q.edited + `"`
	}
	if q.renamed != "" {
		renames = `{"createdAt": "` + q.renamed + `"}`
	}
	return `"lastEditedAt": ` + edited + `, "renames": {"nodes": [` + renames + `]}`
}

var editReport = regexp.MustCompile(`^#(\d+) title or description changed at (\S+), after it was enqueued`)

func TestFollowReportsEditAfterEnqueue(t *testing.T) {
	queued := func(q queuedEdit, removed string) string {
		removal := ""
		if removed != "" {
			removal = `{"createdAt": "` + removed + `", "reason": "manual"}`
		}
		return `{"number": 1398, "id": "PR_1398", "state": "OPEN", ` + q.editFields() + `,
		  "mergeQueueEntry": {"position": 1, "state": "AWAITING_CHECKS", "enqueuedAt": "` + q.enqueued + `"},
		  "timelineItems": {"nodes": [` + removal + `]}}`
	}
	merged := `{"number": 1398, "id": "PR_1398", "state": "MERGED", "merged": true,
	  "mergeCommit": {"oid": "0764c7400000"}, "lastEditedAt": "2026-11-29T20:20:00Z",
	  "timelineItems": {"nodes": []}}`

	const first, again = "2026-11-29T19:54:26Z", "2026-11-29T20:15:00Z"
	edited := queuedEdit{enqueued: first, edited: "2026-11-29T20:07:42Z"}
	requeued := queuedEdit{enqueued: again, edited: "2026-11-29T20:07:42Z"}
	renamed := queuedEdit{enqueued: again, edited: "2026-11-29T20:07:42Z", renamed: "2026-11-29T20:20:00Z"}
	tests := []struct {
		name  string
		polls []string
		want  []string
	}{
		{
			name: "edits while watched",
			polls: []string{
				queued(queuedEdit{enqueued: first, edited: "2026-11-29T19:19:42Z"}, ""),
				queued(edited, ""),
				queued(edited, ""),
				queued(requeued, "2026-11-29T20:14:00Z"),
				queued(renamed, "2026-11-29T20:14:00Z"),
				merged,
			},
			want: []string{
				"poll", "#1398 AWAITING_CHECKS at position 1",
				"poll", "report #1398 2026-11-29T20:07:42Z",
				"poll",
				"poll", "#1398 removed from the queue: manual",
				"poll", "report #1398 2026-11-29T20:20:00Z",
				"poll", "#1398 merged as 0764c7400000",
			},
		},
		{
			name:  "edited before the watch started",
			polls: []string{queued(edited, ""), merged},
			want: []string{
				"poll", "#1398 AWAITING_CHECKS at position 1", "report #1398 2026-11-29T20:07:42Z",
				"poll", "#1398 merged as 0764c7400000",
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
				if err := decodeGraphQL([]byte(`{"data": {"repository": {"pr1398": `+polls[0]+`}}}`), &resp); err != nil {
					t.Fatal(err)
				}
				polls = polls[1:]
				return prsByNumber(resp.Repository, []int{1398})
			}

			if err := follow(t.Context(), []int{1398}, poll, nil, nil, 0, &out, &errOut); err != nil {
				t.Fatalf("follow() error = %v, stderr:\n%s", err, &errOut)
			}

			var got []string
			for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
				_, line, _ = strings.Cut(line, " ")
				if report := editReport.FindStringSubmatch(line); report != nil {
					for _, remedy := range []string{"dequeuePullRequest", "-f id=PR_1398 ", "katl-queue enqueue 1398"} {
						if !strings.Contains(line, remedy) {
							t.Errorf("report lacks %q: %s", remedy, line)
						}
					}
					line = "report #" + report[1] + " " + report[2]
				}
				got = append(got, line)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("follow() printed:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestStatusReportsEditAfterEnqueue(t *testing.T) {
	const enqueued, before, after = "2026-11-29T19:54:26Z", "2026-11-29T19:19:42Z", "2026-11-29T20:07:42Z"
	var entries []string
	for i, q := range []queuedEdit{
		{},
		{edited: before},
		{renamed: before},
		{edited: after},
		{renamed: after},
		{edited: before, renamed: after},
		{edited: after, renamed: before},
	} {
		n := i + 1
		entries = append(entries, fmt.Sprintf(`{"position": %d, "state": "QUEUED", "enqueuedAt": %q,
		  "pullRequest": {"id": "PR_%d", "number": %d, %s}}`, n, enqueued, n, n, q.editFields()))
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

	var got []string
	for _, line := range strings.Split(out.String(), "\n") {
		if report := editReport.FindStringSubmatch(line); report != nil {
			for _, remedy := range []string{"dequeuePullRequest", "-f id=PR_" + report[1] + " ", "katl-queue enqueue " + report[1]} {
				if !strings.Contains(line, remedy) {
					t.Errorf("report lacks %q: %s", remedy, line)
				}
			}
			got = append(got, "#"+report[1]+" "+report[2])
		}
	}
	want := []string{"#4 " + after, "#5 " + after, "#6 " + after, "#7 " + after}
	if !slices.Equal(got, want) {
		t.Errorf("status() reported %q, want %q; output:\n%s", got, want, &out)
	}
}
