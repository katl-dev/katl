// Package automationpr publishes the branches behind automation pull
// requests, such as kernel lock and builder pin updates.
package automationpr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Runner runs gh with args and feeds input to its standard input. A nil
// Runner means ExecGH. A caller supplies its own to classify failures, retry
// idempotent calls or observe them in a test.
type Runner func(ctx context.Context, input []byte, args ...string) ([]byte, error)

// ExecGH runs the gh command. A failure wraps the *exec.ExitError, whose
// Stderr holds gh's diagnostics.
func ExecGH(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	return execGH(ctx, nil, input, args...)
}

func execGH(ctx context.Context, env []string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = append(cmd.Environ(), env...)
	cmd.Stdin = bytes.NewReader(input)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	data, err := cmd.Output()
	if err != nil {
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			exit.Stderr = diagnostics.Bytes()
		}
		return nil, fmt.Errorf("%w: %s", err, diagnostics.String())
	}
	return data, nil
}

// ExecGHAs is ExecGH with gh authenticated by token, for a caller that acts
// under more than one identity.
func ExecGHAs(token string) Runner {
	return func(ctx context.Context, input []byte, args ...string) ([]byte, error) {
		return execGH(ctx, []string{"GH_TOKEN=" + token}, input, args...)
	}
}

// File is one path of a commit. A deleted file has no content, and a file
// with no content that is not deleted is empty.
type File struct {
	Path    string
	Content []byte
	Delete  bool
}

// Proposal is one file written on top of a base commit.
type Proposal struct {
	Repository string
	Base       string
	Branch     string
	Message    string
	Path       string
	Content    []byte
	// Also holds further files of the same commit.
	Also []File
	// Matches returns an error when an existing branch carries different
	// content at Path, so that branch is preserved rather than reused.
	Matches func(existing []byte) error
	// ExactBase makes an existing branch be used as it is, and only when its
	// head is one commit on Base. The branch is never advanced by merging
	// Base into it.
	ExactBase bool
	// Run runs gh; nil means ExecGH.
	Run Runner
}

func (p Proposal) runner() Runner {
	if p.Run == nil {
		return ExecGH
	}
	return p.Run
}

// Commit creates the commit of p on top of p.Base and returns its SHA,
// without a branch. Creating it again only makes another unreferenced commit.
func Commit(ctx context.Context, p Proposal) (string, error) {
	run, api := p.runner(), "repos/"+p.Repository
	var parent struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if _, err := gh(ctx, run, "GET", api+"/git/commits/"+p.Base, nil, &parent); err != nil {
		return "", err
	}
	files := slices.Concat([]File{{Path: p.Path, Content: p.Content}}, p.Also)
	if p.Path == "" {
		files = p.Also
	}
	var entries []map[string]any
	for _, f := range files {
		entry := map[string]any{"path": f.Path, "mode": "100644", "type": "blob"}
		switch {
		case f.Delete:
			entry["sha"] = nil
		case len(f.Content) == 0:
			// A tree entry has no empty inline content, so an empty file is
			// a blob.
			var blob struct {
				SHA string `json:"sha"`
			}
			if _, err := gh(ctx, run, "POST", api+"/git/blobs", map[string]string{"content": "", "encoding": "utf-8"}, &blob); err != nil {
				return "", err
			}
			entry["sha"] = blob.SHA
		default:
			entry["content"] = string(f.Content)
		}
		entries = append(entries, entry)
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if _, err := gh(ctx, run, "POST", api+"/git/trees", map[string]any{"base_tree": parent.Tree.SHA, "tree": entries}, &tree); err != nil {
		return "", err
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if _, err := gh(ctx, run, "POST", api+"/git/commits", map[string]any{"message": p.Message, "tree": tree.SHA, "parents": []string{p.Base}}, &commit); err != nil {
		return "", err
	}
	return commit.SHA, nil
}

// CreateRef creates a branch or tag ref at sha. It fails if the ref exists.
func CreateRef(ctx context.Context, run Runner, repository, ref, sha string) error {
	_, err := gh(ctx, run, "POST", "repos/"+repository+"/git/refs", map[string]string{"ref": ref, "sha": sha}, nil)
	return err
}

// Publish creates Branch with one commit on Base that writes Path, or, when
// Branch already exists, advances it by merging Base and checks its content.
// It never force-updates or recreates a branch, because reviewers and CI may
// be looking at it. It returns the branch head to qualify.
func Publish(ctx context.Context, p Proposal) (string, error) {
	run, api := p.runner(), "repos/"+p.Repository
	var existing struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	_, err := gh(ctx, run, "GET", api+"/git/ref/heads/"+p.Branch, nil, &existing)
	if err == nil {
		if p.ExactBase {
			var head struct {
				Parents []struct {
					SHA string `json:"sha"`
				} `json:"parents"`
			}
			if _, err := gh(ctx, run, "GET", api+"/git/commits/"+existing.Object.SHA, nil, &head); err != nil {
				return "", err
			}
			if len(head.Parents) != 1 || head.Parents[0].SHA != p.Base {
				return "", fmt.Errorf("branch %s is not one commit on %s; delete it and rerun", p.Branch, p.Base)
			}
		} else {
			if _, err := gh(ctx, run, "POST", api+"/merges", map[string]string{"base": p.Branch, "head": p.Base}, nil); err != nil {
				return "", err
			}
			if _, err := gh(ctx, run, "GET", api+"/git/ref/heads/"+p.Branch, nil, &existing); err != nil {
				return "", err
			}
		}
		var file struct {
			Content string `json:"content"`
		}
		if _, err := gh(ctx, run, "GET", api+"/contents/"+p.Path+"?ref="+existing.Object.SHA, nil, &file); err != nil {
			return "", err
		}
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
		if err != nil {
			return "", err
		}
		if err := p.Matches(data); err != nil {
			return "", err
		}
		return existing.Object.SHA, nil
	}
	if !strings.Contains(err.Error(), "HTTP 404") {
		return "", err
	}

	commit, err := Commit(ctx, p)
	if err != nil {
		return "", err
	}
	if err := CreateRef(ctx, run, p.Repository, "refs/heads/"+p.Branch, commit); err != nil {
		return "", err
	}
	return commit, nil
}

func gh(ctx context.Context, run Runner, method, endpoint string, input, output any) ([]byte, error) {
	args := []string{"api", "--method", method, endpoint}
	var body []byte
	if input != nil {
		var err error
		body, err = json.Marshal(input)
		if err != nil {
			return nil, err
		}
		args = append(args, "--input", "-")
	}
	data, err := run(ctx, body, args...)
	if err != nil {
		return nil, fmt.Errorf("GitHub %s %s: %w", method, endpoint, err)
	}
	if output != nil && len(bytes.TrimSpace(data)) != 0 {
		if err := json.Unmarshal(data, output); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// Pull is a pull request that OpenPull opened.
type Pull struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// OpenPull opens a pull request from branch to base.
func OpenPull(ctx context.Context, run Runner, repository, branch, base, title, body string) (Pull, error) {
	var pr Pull
	_, err := gh(ctx, run, "POST", "repos/"+repository+"/pulls", map[string]string{"title": title, "head": branch, "base": base, "body": body}, &pr)
	return pr, err
}

// EnableAutoMerge turns on squash auto-merge for a pull request, pinned to head
// so a push after the decision is not merged unreviewed. Enabling it again is
// harmless.
func EnableAutoMerge(ctx context.Context, run Runner, repository string, number int, head string) error {
	return enableAutoMerge(ctx, run, "--squash", repository, number, head)
}

// EnableRebaseAutoMerge is EnableAutoMerge for a pull request whose commits
// must land as they are, such as a batch of backports to a release branch.
func EnableRebaseAutoMerge(ctx context.Context, run Runner, repository string, number int, head string) error {
	return enableAutoMerge(ctx, run, "--rebase", repository, number, head)
}

func enableAutoMerge(ctx context.Context, run Runner, method, repository string, number int, head string) error {
	if run == nil {
		run = ExecGH
	}
	// A branch without a merge queue refuses a merge that names no method.
	_, err := run(ctx, nil, "pr", "merge", strconv.Itoa(number), "--auto", method, "--match-head-commit", head, "--repo", repository)
	return err
}

// pageSize is the largest page GitHub's list endpoints return.
const pageSize = 100

// list fetches every page of a GitHub list endpoint.
func list[T any](ctx context.Context, run Runner, endpoint string) ([]T, error) {
	separator := "?"
	if strings.Contains(endpoint, "?") {
		separator = "&"
	}
	var all []T
	for page := 1; ; page++ {
		var items []T
		if _, err := gh(ctx, run, "GET", fmt.Sprintf("%s%sper_page=%d&page=%d", endpoint, separator, pageSize, page), nil, &items); err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < pageSize {
			return all, nil
		}
	}
}

type pull struct {
	Number int    `json:"number"`
	Body   string `json:"body"`
	User   struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	Head struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// Supersede keeps only the newest open proposal among the same-repository pull
// requests that author opened from branches named with prefix, and closes the
// rest. A proposal's age is the workflow run that last described it: its
// description must link to that run under repository's actions/runs. Run IDs
// grow with each new run and a rerun keeps its run's ID, so a rerun of an old
// run never closes a newer proposal; it closes its own instead. On a tie the
// proposal from branch wins, since this run just published it. Proposals
// without a run link cannot be ordered and stay open.
//
// Each superseded proposal gets one comment naming the survivor, loses its
// branch, and is closed, in that order: deleting the branch also closes the
// pull request, so a run that stops partway leaves the proposal open for the
// next run to finish. It returns the numbers it closed.
func Supersede(ctx context.Context, repository, prefix, branch, author string, run int64) ([]int, error) {
	api := "repos/" + repository
	pulls, err := list[pull](ctx, ExecGH, api+"/pulls?state=open")
	if err != nil {
		return nil, err
	}
	link := regexp.MustCompile(`/` + regexp.QuoteMeta(repository) + `/actions/runs/([0-9]+)\b`)
	type proposal struct {
		pull
		run int64
	}
	var current *proposal
	var others []proposal
	for _, p := range pulls {
		if p.Head.Repo.FullName != repository || !strings.HasPrefix(p.Head.Ref, prefix) || p.User.Login != author || p.User.Type != "Bot" {
			continue
		}
		m := link.FindStringSubmatch(p.Body)
		if m == nil {
			continue
		}
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("pull request #%d links run %s: %w", p.Number, m[1], err)
		}
		if p.Head.Ref == branch {
			current = &proposal{p, id}
		} else {
			others = append(others, proposal{p, id})
		}
	}
	if current == nil {
		return nil, fmt.Errorf("no open pull request by %s from %s", author, branch)
	}
	if current.run != run {
		return nil, fmt.Errorf("pull request #%d describes run %d, not run %d", current.Number, current.run, run)
	}

	survivor := *current
	for _, p := range others {
		if p.run > survivor.run || (p.run == survivor.run && survivor.Head.Ref != branch && p.Number > survivor.Number) {
			survivor = p
		}
	}
	var closed []int
	for _, p := range append(others, *current) {
		if p.Number == survivor.Number {
			continue
		}
		if err := closeProposal(ctx, api, author, p.pull, fmt.Sprintf("Superseded by #%d.", survivor.Number)); err != nil {
			return closed, err
		}
		closed = append(closed, p.Number)
	}
	return closed, nil
}

func closeProposal(ctx context.Context, api, author string, p pull, comment string) error {
	comments, err := list[struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}](ctx, ExecGH, fmt.Sprintf("%s/issues/%d/comments", api, p.Number))
	if err != nil {
		return err
	}
	commented := false
	for _, c := range comments {
		commented = commented || (c.User.Login == author && c.Body == comment)
	}
	if !commented {
		if _, err := gh(ctx, ExecGH, "POST", fmt.Sprintf("%s/issues/%d/comments", api, p.Number), map[string]string{"body": comment}, nil); err != nil {
			return err
		}
	}
	return discard(ctx, ExecGH, api, p.Number, p.Head.Ref)
}

// Close closes a proposal that will not merge and deletes its branch.
func Close(ctx context.Context, run Runner, repository string, number int, branch string) error {
	if run == nil {
		run = ExecGH
	}
	return discard(ctx, run, "repos/"+repository, number, branch)
}

func discard(ctx context.Context, run Runner, api string, number int, branch string) error {
	// A branch that is already gone answers 422 (or 404); either way the
	// proposal no longer has one.
	if _, err := gh(ctx, run, "DELETE", api+"/git/refs/heads/"+branch, nil, nil); err != nil &&
		!strings.Contains(err.Error(), "HTTP 422") && !strings.Contains(err.Error(), "HTTP 404") {
		return err
	}
	_, err := gh(ctx, run, "PATCH", fmt.Sprintf("%s/pulls/%d", api, number), map[string]string{"state": "closed"}, nil)
	return err
}
