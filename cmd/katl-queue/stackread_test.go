package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The stack answers are recorded from the stacks API.
func TestStackReadModel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		branch  string
		// members are the open pull requests the snapshot holds in the stack.
		members []int
		number  int
		open    []int
		closed  []int
	}{
		{name: "nearest parent first", fixture: "get-open", members: []int{35, 36, 37, 39}, number: 39, open: []int{37, 36, 35}},
		{name: "the bottom has nothing below", fixture: "get-open", members: []int{35, 36, 37, 39}, number: 35},
		{name: "merged pull requests are gone", fixture: "get-merged-parents", members: []int{39}, number: 39},
		{name: "closed ones remain", fixture: "get-closed-parent", members: []int{44}, number: 44, closed: []int{43}},
		{name: "a stack on another branch", fixture: "get-open", branch: "release/v1", members: []int{35, 36, 37, 39}, number: 39},
		{name: "unstacked pull requests are not asked about", number: 39},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := queueSnapshot{Branch: "main", PRs: []prResponse{stackPR(7, "head")}}
			if tc.branch != "" {
				snap.Branch = tc.branch
			}
			var numbers []int
			for _, n := range tc.members {
				pr := stackPR(n, "head")
				pr.Stack = &struct {
					Number int `json:"number"`
				}{38}
				snap.PRs = append(snap.PRs, pr)
				numbers = append(numbers, n)
			}
			arms := ""
			if tc.fixture != "" {
				arms = fmt.Sprintf("  'api repos/katl-dev/katl/stacks?pull_request=%d --hostname github.com') cat 'testdata/stack/%s.200.json' ;;\n", numbers[0], tc.fixture)
			}
			calls := fakeGHCases(t, arms)

			graph, err := newGH().stacks(t.Context(), snap)
			if err != nil {
				t.Fatal(err)
			}

			got := graph[tc.number]
			if parents := parentNumbers(got.open); !slices.Equal(parents, tc.open) {
				t.Errorf("open below #%d = %v, want %v", tc.number, parents, tc.open)
			}
			if !slices.Equal(got.closed, tc.closed) {
				t.Errorf("closed below #%d = %v, want %v", tc.number, got.closed, tc.closed)
			}
			// One read answers for every pull request of a stack.
			if want := min(len(tc.members), 1); len(calls()) != want {
				t.Errorf("reads = %q, want %d", calls(), want)
			}
		})
	}
}

func TestStackStatusOrder(t *testing.T) {
	snap := queueSnapshot{Branch: "main"}
	graph := stacks{
		20: {open: []stackParent{{number: 40}}},
		10: {open: []stackParent{{number: 20}, {number: 40}}},
	}

	var out strings.Builder
	reportStacks(&out, snap, graph)

	if !strings.Contains(out.String(), "#40, #20 -> #10") {
		t.Errorf("status lacks dependency order: %s", &out)
	}
}

func TestEligibleStackBase(t *testing.T) {
	graph := stacks{2: {open: []stackParent{{number: 1, branch: "layer-1"}}}}
	for _, tc := range []struct {
		name   string
		number int
		base   string
		want   bool
	}{
		{name: "on the queue's branch", number: 3, base: "main", want: true},
		{name: "on its stack parent", number: 2, base: "layer-1", want: true},
		{name: "on another branch", number: 2, base: "feature"},
		{name: "on a branch outside a stack", number: 3, base: "layer-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{Branch: "main", Stacks: graph}
			pr := openPR{candidate: candidate{Number: tc.number}, BaseRef: tc.base}

			if got := w.eligible(pr); got != tc.want {
				t.Errorf("eligible(#%d on %s) = %t, want %t", tc.number, tc.base, got, tc.want)
			}
		})
	}
}
