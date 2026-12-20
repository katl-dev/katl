package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// submitSnapshot holds #1, #2 and #3, with the lowest chained of them already
// based on the one below and the rest on main. The queue builds three entries,
// so the three just fit in one stack.
func submitSnapshot(chained int) queueSnapshot {
	snap := queueSnapshot{Branch: "main", BaseOid: "root", BuildLimit: 3,
		PRs: []prResponse{stackPR(1, "h1"), stackPR(2, "h2"), stackPR(3, "h3")}}
	for i := 1; i < chained; i++ {
		snap.PRs[i].BaseRefName = snap.PRs[i-1].HeadRefName
	}
	return snap
}

// submitGitHub is a fake gh holding the pull request bases and bodies and the
// native stacks that writes change. Its files are:
//
//	stack-S          the members of stack S, bottom first
//	into-S           the branch stack S merges into, if not main
//	closed-N         marks #N a closed stack member
//	diverged-A...B   marks head B as not built on head A
//	refuse-KEY       refuses the next write to the path ending in KEY
//	lose-KEY         applies that write, then answers it with HTTP 504
type submitGitHub struct {
	t   *testing.T
	dir string
}

func newSubmitGitHub(t *testing.T, snap queueSnapshot, files map[string]string) submitGitHub {
	t.Helper()
	f := submitGitHub{t: t, dir: t.TempDir()}
	repository := map[string]any{"pr4": map[string]any{"number": 4}, "pr5": map[string]any{"number": 5}}
	for _, pr := range snap.PRs {
		repository[fmt.Sprintf("pr%d", pr.Number)] = pr
	}
	checksFile := stackResponse(t, repository)
	for _, pr := range snap.PRs {
		f.set("base-"+strings.TrimPrefix(pr.ID, "id-"), pr.BaseRefName)
		f.set("body-"+strings.TrimPrefix(pr.ID, "id-"), `""`)
	}
	f.set("opened", "3")
	for name, content := range files {
		f.set(name, content)
	}
	fakeGHCases(t, `
  *defaultBranchRef*) cat `+snapshotFile(t, snap)+` ;;
  "api repos/katl-dev/katl/compare/"*)
    pair=${2##*/}; pair=${pair%%\?*}
    if [ -e "`+f.dir+`/diverged-$pair" ]; then echo root; else printf '%s\n' "${pair%%...*}"; fi ;;
  "api repos/katl-dev/katl/stacks?pull_request="*)
    state=`+f.dir+`
    n=${2##*=}; found=
    for file in "$state"/stack-*; do
      [ -e "$file" ] || continue
      read -r members <"$file"
      case " $members " in *" $n "*) ;; *) continue ;; esac
      s=${file##*-}; list=; sep=
      for m in $members; do
        kind=open; [ -e "$state/closed-$m" ] && kind=closed
        list="$list$sep{\"number\":$m,\"state\":\"$kind\"}"; sep=,
      done
      into=main; [ -e "$state/into-$s" ] && read -r into <"$state/into-$s"
      found="{\"number\":$s,\"base\":{\"ref\":\"$into\"},\"pull_requests\":[$list]}"
    done
    printf '[%s]\n' "$found" ;;
  "api repos/katl-dev/katl/pulls?state=open&head=katl-dev%3A"*)
    head=${2##*%3A}; head=${head%%\?*}
    n=0; [ -e "`+f.dir+`/opened-$head" ] && read -r n <"`+f.dir+`/opened-$head"
    echo "$n" ;;
  "api repos/katl-dev/katl/branches/"*)
    read -r tip <"`+f.dir+`/tip-${2##*/}" || { echo 'gh: Not Found (HTTP 404)' >&2; exit 1; }
    echo "$tip" ;;
  "api repos/katl-dev/katl/commits/"*) cat "`+f.dir+`/message-${2##*/}" ;;
  *"pr1: pullRequest"*|*"pr2: pullRequest"*|*"pr3: pullRequest"*|*"pr4: pullRequest"*) cat `+checksFile+` ;;
  "api repos/katl-dev/katl/pulls/"*)
    n=${2##*/}
    read -r base <"`+f.dir+`/base-$n"; read -r body <"`+f.dir+`/body-$n"
    printf '{"body":%s,"base":{"ref":"%s"}}\n' "$body" "$base" ;;
  "api --method "*)
    state=`+f.dir+`
    path=${4#repos/katl-dev/katl/}; key=${path##*/}
    payload=$(cat)
    printf '%s %s %s\n' "$3" "$path" "$payload" >>"$state/writes"
    if [ -s "$state/refuse-$key" ]; then
      : >"$state/refuse-$key"; echo 'gh: Validation Failed (HTTP 422)' >&2; exit 1
    fi
    value=${payload#*:}; value=${value%\}}
    case "$3 $path" in
      "PATCH pulls/"*)
        case "$payload" in
          '{"base":'*) value=${value#\"}; printf '%s\n' "${value%\"}" >"$state/base-$key" ;;
          *) printf '%s\n' "$value" >"$state/body-$key" ;;
        esac ;;
      "POST pulls")
        n=$(($(cat "$state/opened") + 1)); echo "$n" >"$state/opened"
        head=${payload#*\"head\":\"}; head=${head%%\"*}
        echo "$n" >"$state/opened-$head"; echo "$head" >"$state/head-$n"
        base=${payload#*\"base\":\"}; base=${base%%\"*}
        echo "$base" >"$state/base-$n"; echo '""' >"$state/body-$n"
        echo "{\"number\":$n}" ;;
      "POST stacks"*)
        value=${value#\[}; value=${value%\]}
        added=; IFS=,; for m in $value; do added="$added $m"; done; unset IFS
        s=57; members=
        if [ "$path" != stacks ]; then
          s=${path#stacks/}; s=${s%/add}; read -r members <"$state/stack-$s"
        fi
        printf '%s\n' "$members$added" >"$state/stack-$s" ;;
    esac
    if [ -s "$state/lose-$key" ]; then
      : >"$state/lose-$key"; echo 'gh: Gateway Timeout (HTTP 504)' >&2; exit 1
    fi ;;`)
	return f
}

func (f submitGitHub) set(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// submit runs one submit of pull requests and returns the writes it made.
func (f submitGitHub) submit(numbers ...int) (writes []string, output string, err error) {
	f.t.Helper()
	var refs []stackRef
	for _, n := range numbers {
		refs = append(refs, stackRef{Number: n})
	}
	return f.submitRefs(refs...)
}

func (f submitGitHub) submitRefs(refs ...stackRef) (writes []string, output string, err error) {
	f.t.Helper()
	log := filepath.Join(f.dir, "writes")
	if err := os.Remove(log); err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}

	g := newGH()
	g.readDelay = time.Millisecond
	var out bytes.Buffer
	err = submitStack(context.Background(), g, refs, &out)

	logged, readErr := os.ReadFile(log)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		f.t.Fatal(readErr)
	}
	if len(logged) > 0 {
		writes = strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
	}
	return writes, out.String(), err
}

// wantSubmit runs a submit that must succeed with exactly these writes and
// output.
func (f submitGitHub) wantSubmit(numbers []int, writes []string, output string) {
	f.t.Helper()
	gotWrites, gotOutput, err := f.submit(numbers...)
	if err != nil {
		f.t.Fatalf("submit %v = %v; output:\n%s", numbers, err, gotOutput)
	}
	if !slices.Equal(gotWrites, writes) {
		f.t.Errorf("submit %v wrote %q, want %q", numbers, gotWrites, writes)
	}
	if gotOutput != output {
		f.t.Errorf("submit %v printed %q, want %q", numbers, gotOutput, output)
	}
}

const (
	retarget2 = `PATCH pulls/2 {"base":"branch-1"}`
	retarget3 = `PATCH pulls/3 {"base":"branch-2"}`
	create123 = `POST stacks {"pull_requests":[1,2,3]}`
	add3      = `POST stacks/57/add {"pull_requests":[3]}`

	created123 = "#2 base -> branch-1\n#3 base -> branch-2\nstack #57: #1 <- #2 <- #3 (created)\n"
)

func TestSubmitStackCreatesOnce(t *testing.T) {
	f := newSubmitGitHub(t, submitSnapshot(1), nil)

	f.wantSubmit([]int{1, 2, 3}, []string{retarget2, retarget3, create123}, created123)
	f.wantSubmit([]int{1, 2, 3}, nil, "stack #57: #1 <- #2 <- #3 (unchanged)\n")
}

// branchesSnapshot holds only #1; branch-2 and branch-3 are pushed, each on
// the one below, but have no pull request.
func branchesSnapshot() (queueSnapshot, map[string]string) {
	snap := queueSnapshot{Branch: "main", BaseOid: "root", BuildLimit: 3, PRs: []prResponse{stackPR(1, "h1")}}
	return snap, map[string]string{
		"tip-branch-2": "h2", "message-h2": "Layer 2\n\nBody of layer 2.",
		"tip-branch-3": "h3", "message-h3": "Layer 3",
	}
}

func TestSubmitStackOpensMissingPulls(t *testing.T) {
	snap, files := branchesSnapshot()
	f := newSubmitGitHub(t, snap, files)
	refs := []stackRef{{Number: 1}, {Branch: "branch-2"}, {Branch: "branch-3"}}

	writes, output, err := f.submitRefs(refs...)
	if err != nil {
		t.Fatalf("submit = %v; output:\n%s", err, output)
	}
	// Each pull request opens on the branch below, ready for review, before
	// the stack is made: a stack can only hold pull requests that exist.
	wantWrites := []string{
		`POST pulls {"base":"branch-1","body":"Body of layer 2.","draft":false,"head":"branch-2","title":"Layer 2"}`,
		`POST pulls {"base":"branch-2","body":"","draft":false,"head":"branch-3","title":"Layer 3"}`,
		`POST stacks {"pull_requests":[1,4,5]}`,
	}
	if !slices.Equal(writes, wantWrites) {
		t.Errorf("wrote %q, want %q", writes, wantWrites)
	}
	wantOutput := "#4 opened for branch-2 on branch-1\n#5 opened for branch-3 on branch-2\nstack #57: #1 <- #4 <- #5 (created)\n"
	if output != wantOutput {
		t.Errorf("printed %q, want %q", output, wantOutput)
	}
}

// A branch that has a pull request is that pull request, so a run that follows
// an interrupted one finds what it opened.
func TestSubmitStackNamesPullsByBranch(t *testing.T) {
	f := newSubmitGitHub(t, submitSnapshot(1), nil)

	writes, output, err := f.submitRefs(stackRef{Branch: "branch-1"}, stackRef{Branch: "branch-2"}, stackRef{Number: 3})
	if want := []string{retarget2, retarget3, create123}; err != nil || !slices.Equal(writes, want) || output != created123 {
		t.Errorf("submit = %v, wrote %q, printed %q; want writes %q and %q", err, writes, output, want, created123)
	}
}

func TestSubmitStackReadsBackLostPullOpening(t *testing.T) {
	snap, files := branchesSnapshot()
	files["lose-pulls"] = "once"
	f := newSubmitGitHub(t, snap, files)

	writes, output, err := f.submitRefs(stackRef{Number: 1}, stackRef{Branch: "branch-2"})
	if err != nil || len(writes) != 2 || !strings.HasSuffix(output, "(created)\n") {
		t.Errorf("submit = %v, wrote %q, printed %q; want one opening and one stack", err, writes, output)
	}
}

// Opening a pull request cannot be undone by this command, so every refusal
// comes before the first one is opened.
func TestSubmitStackOpensNothingBeforeRefusing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*queueSnapshot, map[string]string)
		refs   []stackRef
		want   string
	}{
		{"deeper than the queue builds", func(s *queueSnapshot, _ map[string]string) { s.BuildLimit = 2 },
			[]stackRef{{Number: 1}, {Branch: "branch-2"}, {Branch: "branch-3"}},
			"split the stack: run katl-queue stack submit 1 branch-2 now, and add branch branch-3 once #1 merges"},
		{"branch not on the one below", func(_ *queueSnapshot, f map[string]string) { f["diverged-h2...h3"] = "" },
			[]stackRef{{Number: 1}, {Branch: "branch-2"}, {Branch: "branch-3"}},
			"branch branch-3 does not build on branch branch-2; rebase it onto branch-2 and push"},
		{"branch not pushed", func(_ *queueSnapshot, f map[string]string) { delete(f, "tip-branch-3") },
			[]stackRef{{Number: 1}, {Branch: "branch-2"}, {Branch: "branch-3"}},
			"branch branch-3 is not on GitHub; push it first"},
		{"member below is a draft", func(s *queueSnapshot, _ map[string]string) { s.PRs[0].IsDraft = true },
			[]stackRef{{Number: 1}, {Branch: "branch-2"}},
			"#1 is a draft"},
		{"new branch below a stack member", func(s *queueSnapshot, f map[string]string) {
			s.PRs = append(s.PRs, stackPR(3, "h3"))
			f["stack-57"] = "1 3"
		}, []stackRef{{Number: 1}, {Branch: "branch-2"}, {Number: 3}},
			"#3 is in stack #57 in another order"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, files := branchesSnapshot()
			tc.change(&snap, files)
			f := newSubmitGitHub(t, snap, files)

			writes, output, err := f.submitRefs(tc.refs...)
			if !errors.Is(err, errConflict) || !strings.Contains(output, tc.want) {
				t.Errorf("submit = %v, printed %q, want a refusal with %q", err, output, tc.want)
			}
			if len(writes) != 0 {
				t.Errorf("wrote %q before refusing", writes)
			}
		})
	}
}

func TestSubmitStackReportsFailedChecks(t *testing.T) {
	snap := submitSnapshot(3)
	var checks headCommits
	raw := `{"nodes": [{"commit": {"oid": "h2", "statusCheckRollup": {"contexts": {"nodes": [
	  {"__typename": "CheckRun", "name": "CI", "conclusion": "FAILURE", "detailsUrl": "https://example.test/run/9", "isRequired": true},
	  {"__typename": "CheckRun", "name": "lint", "conclusion": "FAILURE", "detailsUrl": "https://example.test/run/10", "isRequired": false}]}}}}]}`
	if err := json.Unmarshal([]byte(raw), &checks); err != nil {
		t.Fatal(err)
	}
	snap.PRs[1].HeadChecks = checks
	f := newSubmitGitHub(t, snap, nil)

	writes, output, err := f.submit(1, 2, 3)
	if !errors.Is(err, errConflict) {
		t.Errorf("submit = %v, want errConflict", err)
	}
	want := "stack #57: #1 <- #2 <- #3 (created)\nneeds attention: #2: required check CI failure on its head: https://example.test/run/9\n"
	if !strings.HasSuffix(output, want) || strings.Contains(output, "lint") {
		t.Errorf("printed %q, want it to end with %q and omit the optional check", output, want)
	}
	if len(writes) == 0 || writes[len(writes)-1] != create123 {
		t.Errorf("wrote %q, want the stack made", writes)
	}
}

func TestSubmitStackResumesAfterRefusedAdd(t *testing.T) {
	f := newSubmitGitHub(t, submitSnapshot(2), map[string]string{"stack-57": "1 2", "refuse-add": "once"})

	writes, output, err := f.submit(1, 2, 3)
	if err == nil || errors.Is(err, errConflict) || !strings.Contains(err.Error(), "HTTP 422") {
		t.Fatalf("submit = %v, want the failed write; output:\n%s", err, output)
	}
	if want := []string{retarget3, add3}; !slices.Equal(writes, want) {
		t.Errorf("first submit wrote %q, want %q", writes, want)
	}

	f.wantSubmit([]int{1, 2, 3}, []string{add3}, "stack #57: #1 <- #2 <- #3 (extended)\n")
}

func TestSubmitStackReadsBackLostWrites(t *testing.T) {
	for name, lost := range map[string]string{"stack creation": "lose-stacks", "base update": "lose-2"} {
		t.Run(name, func(t *testing.T) {
			f := newSubmitGitHub(t, submitSnapshot(1), map[string]string{lost: "once"})

			f.wantSubmit([]int{1, 2, 3}, []string{retarget2, retarget3, create123}, created123)
		})
	}
}

func TestSubmitStackExtends(t *testing.T) {
	queued := submitSnapshot(2)
	addQueueEntry(&queued, queued.PRs[0])
	for _, tc := range []struct {
		name  string
		snap  queueSnapshot
		files map[string]string
	}{
		{"above a queued member it leaves alone", queued, map[string]string{"stack-57": "1 2"}},
		{"above a merged bottom", submitSnapshot(2), map[string]string{"stack-57": "9 1 2", "closed-9": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubmitGitHub(t, tc.snap, tc.files)

			f.wantSubmit([]int{1, 2, 3}, []string{retarget3, add3},
				"#3 base -> branch-2\nstack #57: #1 <- #2 <- #3 (extended)\n")
		})
	}
}

func TestSubmitStackStripsFooters(t *testing.T) {
	f := newSubmitGitHub(t, submitSnapshot(3), map[string]string{
		"body-1": `"Layer 1."`,
		"body-2": `"Layer 2.\n\n---\n\n<sub>Stack created with <a href=\"https://github.com/github/gh-stack\">GitHub Stacks CLI</a></sub>"`,
	})

	f.wantSubmit([]int{1, 2, 3}, []string{`PATCH pulls/2 {"body":"Layer 2."}`, create123},
		"stack #57: #1 <- #2 <- #3 (created)\n")
}

func TestSubmitStackRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		chained int
		change  func(*queueSnapshot)
		files   map[string]string
		numbers []int
		want    []string
	}{
		{name: "deeper than the queue builds", change: func(s *queueSnapshot) { s.BuildLimit = 2 },
			want: []string{"3 open pull requests are more than the merge queue builds at once (max_entries_to_build is 2)",
				"run katl-queue stack submit 1 2 now, and add #3 once #1 merges"}},
		{name: "extension beyond what the queue builds", chained: 2, files: map[string]string{"stack-57": "1 2"},
			change: func(s *queueSnapshot) { s.BuildLimit = 2 },
			want:   []string{"max_entries_to_build is 2", "add #3 once #1 merges"}},
		{name: "stack already too deep", chained: 3, files: map[string]string{"stack-57": "1 2 3"}, numbers: []int{1, 2},
			change: func(s *queueSnapshot) { s.BuildLimit = 2 },
			want:   []string{"stack #57 is too deep", "unstack it and submit the lowest 2"}},
		{name: "not open", numbers: []int{1, 2, 9}, want: []string{"#9 is not an open pull request"}},
		{name: "draft", change: func(s *queueSnapshot) { s.PRs[1].IsDraft = true },
			want: []string{"#2 is a draft; mark it ready for review"}},
		{name: "fork", change: func(s *queueSnapshot) { s.PRs[1].IsCrossRepository = true },
			want: []string{"#2 comes from a fork"}},
		{name: "not built on the one below", files: map[string]string{"diverged-h2...h3": ""},
			want: []string{"#3 does not build on #2; rebase it onto branch-2 and push"}},
		{name: "reversed order", chained: 2, files: map[string]string{"stack-57": "1 2"}, numbers: []int{2, 1},
			want: []string{"#2 is in stack #57 in another order; fix the order or unstack it"}},
		{name: "omits the bottom", chained: 3, files: map[string]string{"stack-57": "1 2 3"}, numbers: []int{2, 3},
			want: []string{"#2 is in stack #57 in another order"}},
		{name: "omits a middle member", chained: 3, files: map[string]string{"stack-57": "1 2 3"}, numbers: []int{1, 3},
			want: []string{"#3 is in stack #57 in another order"}},
		{name: "two stacks", files: map[string]string{"stack-57": "1", "stack-58": "2"},
			want: []string{"#2 is in stack #58, not stack #57; unstack it"}},
		{name: "stack into another branch", files: map[string]string{"stack-57": "1", "into-57": "release"},
			want: []string{"#1 is in stack #57, which merges into release; unstack it"}},
		{name: "queued pull request would join", chained: 2, files: map[string]string{"stack-57": "1 2"},
			change: func(s *queueSnapshot) { addQueueEntry(s, s.PRs[2]) },
			want:   []string{"#3 is in the merge queue", "-f id=id-3 ", "dequeuePullRequest", "run stack submit again"}},
		{name: "queued pull request on the right base would join", chained: 3, files: map[string]string{"stack-57": "1 2"},
			change: func(s *queueSnapshot) { addQueueEntry(s, s.PRs[2]) },
			want:   []string{"#3 is in the merge queue"}},
		{name: "queued member would be retargeted", files: map[string]string{"stack-57": "1 2"},
			change: func(s *queueSnapshot) { addQueueEntry(s, s.PRs[1]) },
			want:   []string{"#2 is in the merge queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := submitSnapshot(tc.chained)
			if tc.change != nil {
				tc.change(&snap)
			}
			f := newSubmitGitHub(t, snap, tc.files)
			numbers := tc.numbers
			if numbers == nil {
				numbers = []int{1, 2, 3}
			}

			writes, output, err := f.submit(numbers...)
			if !errors.Is(err, errConflict) {
				t.Errorf("submit = %v, want errConflict", err)
			}
			if !strings.HasPrefix(output, "refusing to submit the stack: ") {
				t.Errorf("output = %q, want a refusal", output)
			}
			for _, want := range tc.want {
				if !strings.Contains(output, want) {
					t.Errorf("output = %q, want %q", output, want)
				}
			}
			if len(writes) != 0 {
				t.Errorf("wrote %q before refusing", writes)
			}
		})
	}
}

func TestStackCommandArguments(t *testing.T) {
	calls := fakeGHCases(t, "")
	for _, args := range [][]string{
		{"stack"},
		{"stack", "submit", "1"},
		{"stack", "create", "1", "2"},
		{"stack", "submit", "1", "bad name"},
		{"stack", "submit", "1", "-branch"},
		{"stack", "submit", "1", "branch/"},
		{"stack", "submit", "feature", "feature"},
		{"stack", "submit", "0", "2"},
		{"stack", "submit", "1", "2147483648"},
		{"stack", "submit", "1", "2", "1"},
		{"stack", "submit", "1", "#1"},
	} {
		err := run(context.Background(), args, io.Discard, io.Discard)
		if err == nil || errors.Is(err, errConflict) {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}

	var out bytes.Buffer
	if err := run(context.Background(), []string{"stack", "--help"}, &out, io.Discard); err != nil || out.String() != stackUsage+"\n" {
		t.Errorf("stack --help = %v, printed %q", err, out.String())
	}
	if got := calls(); got != nil {
		t.Errorf("called gh: %q", got)
	}
}
