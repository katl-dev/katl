package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// scratchObjects runs git against a repository with a throwaway object
// directory layered over the repository's own. Fetched objects, merge
// results and simulation commits land only in the throwaway directory, and no
// command it runs names a ref, so branches, the index and the working tree
// are never touched.
type scratchObjects struct {
	repo string
	dir  string
	env  []string
	// config is passed to every git command as leading arguments.
	config []string
}

func newScratchObjects(repo string, env []string) (*scratchObjects, error) {
	dir, err := os.MkdirTemp("", "katl-queue-objects-")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	cmd.Dir = repo
	cmd.Env = env
	out, err := cmd.Output()
	alternates := strings.TrimSpace(string(out))
	if err != nil {
		// Packaged read commands also work outside a checkout.
		cmd := exec.Command("git", "init", "--quiet", "--bare", dir)
		env = gitEnvFrom(env)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			os.RemoveAll(dir)
			return nil, fmt.Errorf("initialize temporary repository: %w: %s", err, out)
		}
		repo = dir
		return &scratchObjects{repo: repo, dir: dir, env: env}, nil
	}
	return &scratchObjects{
		repo: repo,
		dir:  dir,
		env: append(
			append([]string(nil), env...),
			"GIT_OBJECT_DIRECTORY="+dir,
			"GIT_ALTERNATE_OBJECT_DIRECTORIES="+alternates,
			"GIT_AUTHOR_NAME=katl-queue",
			"GIT_AUTHOR_EMAIL=katl-queue@invalid",
			"GIT_COMMITTER_NAME=katl-queue",
			"GIT_COMMITTER_EMAIL=katl-queue@invalid",
		),
	}, nil
}

func (s *scratchObjects) Close() error {
	return os.RemoveAll(s.dir)
}

func (s *scratchObjects) git(ctx context.Context, args ...string) (string, error) {
	return s.gitWithInput(ctx, nil, args...)
}

func (s *scratchObjects) gitWithInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append(append([]string(nil), s.config...), "-c", "gc.auto=0", "-c", "maintenance.auto=false"), args...)...)
	cmd.Dir = s.repo
	cmd.Env = s.env
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// fetch copies the named commits from remote without writing any ref or
// FETCH_HEAD.
func (s *scratchObjects) fetch(ctx context.Context, remote string, oids ...string) error {
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote}, oids...)
	_, err := s.git(ctx, args...)
	return err
}

// ensure fetches from remote whichever of the named commits are missing.
func (s *scratchObjects) ensure(ctx context.Context, remote string, oids ...string) error {
	for _, oid := range oids {
		if _, err := s.git(ctx, "cat-file", "-e", oid+"^{commit}"); err == nil {
			continue
		}
		if err := s.fetch(ctx, remote, oid); err != nil {
			return err
		}
	}
	return nil
}

func (s *scratchObjects) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	_, err := s.git(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// merge merges two commits and returns the merged tree, or the conflicted
// paths when they do not merge cleanly.
func (s *scratchObjects) merge(ctx context.Context, ours, theirs string) (tree string, conflicts []string, err error) {
	out, err := s.git(ctx, "merge-tree", "--write-tree", "--name-only", "--no-messages", ours, theirs)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	var exit *exec.ExitError
	switch {
	case err == nil:
		return lines[0], nil, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1 && len(lines) > 1:
		return "", dedupe(lines[1:]), nil
	default:
		return "", nil, err
	}
}

func (s *scratchObjects) commit(ctx context.Context, tree string, parents ...string) (string, error) {
	args := []string{"commit-tree", tree, "-m", "katl-queue simulation"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := s.git(ctx, args...)
	return strings.TrimSpace(out), err
}

func dedupe(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

type queuedPR struct {
	Number int
	Head   string
	// Closes lists the issues the pull request closes.
	Closes       []int
	Parents      []int
	StackBlocked bool
}

type simulation struct {
	// Applied lists the queued pull requests the candidate was merged
	// over, in queue order.
	Applied []int
	// Evicted lists queued pull requests that conflict with an entry ahead
	// of them; the queue will remove them, so they are left out.
	Evicted []int
	// ConflictWith is the queued pull request whose addition first makes
	// the candidate conflict, or 0 when it conflicts with the base itself.
	ConflictWith  int
	Conflicts     []string
	MissingParent int
}

func (s simulation) clean() bool { return len(s.Conflicts) == 0 && s.MissingParent == 0 }

// simulate merges candidate onto base plus the queue, in queue order, the way
// the merge queue would build its merge group. A candidate already in the
// queue is merged over only the entries ahead of it, since entries behind it
// are built on top of it.
func simulate(ctx context.Context, objects *scratchObjects, base string, queue []queuedPR, candidate queuedPR) (simulation, error) {
	var sim simulation
	for i, pr := range queue {
		if pr.Number == candidate.Number {
			queue = queue[:i]
			break
		}
	}

	// states[i] is base with the first i applied entries merged.
	states := []string{base}
	for _, pr := range queue {
		if pr.StackBlocked || slices.ContainsFunc(pr.Parents, func(n int) bool { return !slices.Contains(sim.Applied, n) }) {
			sim.Evicted = append(sim.Evicted, pr.Number)
			continue
		}
		tip := states[len(states)-1]
		tree, conflicts, err := objects.merge(ctx, tip, pr.Head)
		if err != nil {
			return sim, err
		}
		if conflicts != nil {
			sim.Evicted = append(sim.Evicted, pr.Number)
			continue
		}
		next, err := objects.commit(ctx, tree, tip, pr.Head)
		if err != nil {
			return sim, err
		}
		states = append(states, next)
		sim.Applied = append(sim.Applied, pr.Number)
	}

	start := 0
	for _, parent := range candidate.Parents {
		i := slices.Index(sim.Applied, parent)
		if i < 0 {
			sim.MissingParent = parent
			return sim, nil
		}
		start = max(start, i+1)
	}
	for i := start; i < len(states); i++ {
		_, conflicts, err := objects.merge(ctx, states[i], candidate.Head)
		if err != nil {
			return sim, err
		}
		if conflicts == nil {
			continue
		}
		// A candidate with parents is first judged behind the last of them,
		// though an entry ahead of that parent may be what it conflicts with.
		// The walk stops short of the base: a candidate that waits on parents
		// is not one to rebase onto it.
		first := i
		for i == start && first > 1 {
			_, earlier, err := objects.merge(ctx, states[first-1], candidate.Head)
			if err != nil {
				return sim, err
			}
			if earlier == nil {
				break
			}
			first--
		}
		if first > 0 {
			sim.ConflictWith = sim.Applied[first-1]
		}
		sim.Conflicts = conflicts
		return sim, nil
	}
	return sim, nil
}
