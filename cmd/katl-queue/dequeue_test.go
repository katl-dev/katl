package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDequeue(t *testing.T) {
	const (
		queued = `"mergeQueueEntry":{"position":1,"state":"QUEUED"}`
		auto   = `"autoMergeRequest":{"enabledAt":"2026-12-01T00:00:00Z"}`
	)
	for _, tc := range []struct {
		name string
		// before, disabled and after are the pull request's queue fields at
		// first, once auto-merge is turned off and once the dequeue is sent.
		before, disabled, after string
		state                   string
		// answer is what gh does with the mutation.
		answer string
		// writes names the changes GitHub is asked for, in order.
		writes   []string
		want     string
		conflict bool
	}{
		{
			name:   "queued",
			before: queued,
			writes: []string{"dequeue"},
			want:   "#7 removed from the merge queue",
		},
		{
			name:     "queued with auto-merge",
			before:   queued + "," + auto,
			disabled: queued,
			writes:   []string{"disable", "dequeue"},
			want:     "#7 auto-merge turned off",
		},
		{
			name:   "waiting to join",
			before: auto,
			writes: []string{"disable"},
			want:   "#7 auto-merge turned off",
		},
		{
			name:     "joins while auto-merge is turned off",
			before:   auto,
			disabled: queued,
			writes:   []string{"disable", "dequeue"},
			want:     "#7 removed from the merge queue",
		},
		{
			name: "neither",
			want: "#7 is not in the merge queue and auto-merge is off",
		},
		{
			name:     "merged",
			state:    "MERGED",
			want:     "it is merged",
			conflict: true,
		},
		{
			name:     "refused",
			before:   queued,
			after:    queued,
			answer:   `echo 'gh: No merge queue found' >&2; exit 1`,
			writes:   []string{"dequeue"},
			want:     "based on stale: GitHub refused: gh: No merge queue found",
			conflict: true,
		},
		{
			name:     "refused with auto-merge",
			before:   queued + "," + auto,
			disabled: queued,
			after:    queued,
			answer:   `echo 'gh: No merge queue found' >&2; exit 1`,
			writes:   []string{"disable", "dequeue"},
			want:     "#7 auto-merge turned off\nrefusing to dequeue #7",
			conflict: true,
		},
		{
			name:   "server error after it took effect",
			before: queued,
			answer: `echo 'gh: (HTTP 502)' >&2; exit 1`,
			writes: []string{"dequeue"},
			want:   "#7 removed from the merge queue",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := tc.state
			if state == "" {
				state = "OPEN"
			}
			write := func(name, fields string) {
				if fields != "" {
					fields = "," + fields
				}
				pr := fmt.Sprintf(`{"data":{"repository":{"pr7":{"number":7,"id":"PR_7","state":%q,"merged":%t,"baseRefName":"stale"%s}}}}`, state, state == "MERGED", fields)
				if err := os.WriteFile(filepath.Join(dir, name), []byte(pr), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("before", tc.before)
			write("disabled", tc.disabled)
			write("after", tc.after)
			calls := fakeGHCases(t, strings.ReplaceAll(`
  *dequeuePullRequest*) : >'DIR/sent'; `+tc.answer+` ;;
  *'pr7: pullRequest'*) if [ -f 'DIR/sent' ]; then cat 'DIR/after'; elif [ -f 'DIR/off' ]; then cat 'DIR/disabled'; else cat 'DIR/before'; fi ;;
  *'stacks?pull_request='*) echo '[]' ;;
  'pr merge 7 --disable-auto '*) : >'DIR/off' ;;`, "DIR", dir))
			g := newGH()
			g.readDelay = time.Millisecond

			var out bytes.Buffer
			err := dequeue(t.Context(), g, 7, &out)

			if errors.Is(err, errConflict) != tc.conflict || err != nil && !tc.conflict {
				t.Fatalf("dequeue = %v; output:\n%s", err, &out)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, &out)
			}
			var writes []string
			for _, call := range calls() {
				switch {
				case strings.Contains(call, "dequeuePullRequest"):
					writes = append(writes, "dequeue")
				case strings.HasPrefix(call, "pr merge"):
					writes = append(writes, "disable")
				}
			}
			if !slices.Equal(writes, tc.writes) {
				t.Errorf("writes = %v, want %v", writes, tc.writes)
			}
		})
	}
}
