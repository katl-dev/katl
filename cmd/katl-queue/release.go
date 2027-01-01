package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
)

// enqueueRelease turns on rebase auto-merge for a pull request into a release
// branch. Such a branch has no merge queue, and a batch of backports lands as
// its own commits, so neither the simulation nor a squash merge applies.
func enqueueRelease(ctx context.Context, g *gh, pr prResponse, out io.Writer) error {
	number, base := pr.Number, pr.BaseRefName
	refuse := func(format string, args ...any) error {
		fmt.Fprintf(out, "#%d %s\nrefusing to enqueue #%d\n", number, fmt.Sprintf(format, args...), number)
		return errConflict
	}
	if pr.Merged || pr.State != "OPEN" {
		return refuse("is %s", strings.ToLower(pr.State))
	}

	snap, err := g.snapshot(ctx)
	if err != nil {
		return err
	}
	listed := slices.IndexFunc(snap.PRs, func(p prResponse) bool {
		return p.Number == number && p.HeadRefOid == pr.HeadRefOid && p.BaseRefName == base
	})
	if listed < 0 {
		return fmt.Errorf("#%d changed while reading it; try again", number)
	}
	batch, err := g.releaseBatch(ctx, number)
	if err != nil {
		return err
	}
	if batch.head != pr.HeadRefOid {
		return fmt.Errorf("#%d changed while reading it; try again", number)
	}
	// An auto-merge that would squash is reported before anything else can
	// refuse, since it stays armed.
	if batch.autoMethod != "" && batch.autoMethod != "REBASE" {
		return refuse("has auto-merge enabled with the %s method; run katl-queue dequeue %d, then enqueue again", strings.ToLower(batch.autoMethod), number)
	}

	objects, err := newRemoteObjects()
	if err != nil {
		return err
	}
	defer objects.Close()
	reason, err := g.handRefusal(ctx, objects, snap, snap.PRs[listed])
	if err != nil {
		return err
	}
	if reason != "" {
		return refuse("%s", reason)
	}
	// A person may retry failed checks through the merge queue, but here
	// auto-merge would only wait for them.
	if len(observe(pr).FailedRequired) > 0 {
		return refuse("%s", stateChecksFailed.reason(openPR{}))
	}

	if problems := batch.problems(); len(problems) > 0 {
		return refuse("has commits that cannot land by rebase merge:\n  %s", strings.Join(problems, "\n  "))
	}

	// The release ruleset requires an up-to-date branch, so auto-merge would
	// wait for ever on one that is behind.
	tip := snap.baseTip(number)
	mergeBase, err := g.mergeBase(ctx, tip, pr.HeadRefOid)
	if err != nil {
		return err
	}
	if mergeBase != tip {
		return refuse("is behind %s; rebase it onto origin/%s and push with --force-with-lease", base, base)
	}

	fmt.Fprintf(out, "#%d review approval is not checked for a release branch PR\n", number)
	landing := fmt.Sprintf("it lands on %s as %d commits by rebase merge when its required checks pass", base, len(batch.commits))
	if batch.autoMethod == "REBASE" {
		fmt.Fprintf(out, "#%d already has rebase auto-merge enabled; %s\n", number, landing)
		return nil
	}
	if err := g.enableRebaseAutoMerge(ctx, number, pr.HeadRefOid); err != nil {
		return err
	}
	fmt.Fprintf(out, "#%d auto-merge enabled; %s\n", number, landing)
	return nil
}

// releaseBatch is what a release branch pull request would land.
type releaseBatch struct {
	head string
	// autoMethod is the merge method of the enabled auto-merge, empty when it
	// is off.
	autoMethod string
	commits    []batchCommit
}

type batchCommit struct {
	Oid     string `json:"oid"`
	Message string `json:"message"`
	Parents struct {
		TotalCount int `json:"totalCount"`
	} `json:"parents"`
}

// releaseBatch reads every commit of the pull request. The REST listing stops
// at 250 commits, so it pages through GraphQL.
func (g *gh) releaseBatch(ctx context.Context, number int) (releaseBatch, error) {
	var batch releaseBatch
	type node struct {
		Commit batchCommit `json:"commit"`
	}
	nodes, err := readGitHubPages(ctx, "null", func(ctx context.Context, cursor string) (githubConnection[node], error) {
		query := fmt.Sprintf(`query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: %d) {
      headRefOid
      autoMergeRequest { mergeMethod }
      commits(first: 100, after: %s) { %s nodes { commit { oid message parents { totalCount } } } }
    }
  }
}`, number, cursor, githubPageInfo)
		var resp struct {
			Repository struct {
				PullRequest *struct {
					HeadRefOid       string `json:"headRefOid"`
					AutoMergeRequest *struct {
						MergeMethod string `json:"mergeMethod"`
					} `json:"autoMergeRequest"`
					Commits githubConnection[node] `json:"commits"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := g.graphql(ctx, query, &resp); err != nil {
			return githubConnection[node]{}, err
		}
		pr := resp.Repository.PullRequest
		if pr == nil {
			return githubConnection[node]{}, fmt.Errorf("pull request #%d not found", number)
		}
		if batch.head != "" && batch.head != pr.HeadRefOid {
			return githubConnection[node]{}, fmt.Errorf("#%d changed while reading its commits; try again", number)
		}
		batch.head = pr.HeadRefOid
		if pr.AutoMergeRequest != nil {
			batch.autoMethod = pr.AutoMergeRequest.MergeMethod
		}
		return pr.Commits, nil
	})
	if err != nil {
		return releaseBatch{}, err
	}
	for _, n := range nodes {
		batch.commits = append(batch.commits, n.Commit)
	}
	return batch, nil
}

// problems names the commits that may not land on a release branch.
func (b releaseBatch) problems() []string {
	var problems []string
	for _, c := range b.commits {
		subject, body, _ := strings.Cut(c.Message, "\n")
		name := short(c.Oid) + " " + subject
		if c.Parents.TotalCount > 1 {
			problems = append(problems, name+": is a merge commit")
			continue
		}
		// Only presence is checked. The canonical parser, which also decides
		// what a note says, is count-release-notes in
		// scripts/katl-release-artifacts.
		if !slices.ContainsFunc(strings.Split(body, "\n"), func(line string) bool {
			return strings.HasPrefix(line, "Release-Note:")
		}) {
			problems = append(problems, name+": has no Release-Note: trailer")
		}
	}
	return problems
}
