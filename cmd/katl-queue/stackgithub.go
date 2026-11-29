package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/katl/internal/queueadmission"
)

// nativeStack is a GitHub stack as the stacks API reports it.
type nativeStack struct {
	Number int `json:"number"`
	// Base is the branch the whole stack merges into.
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	// PullRequests lists the stack bottom first, including those already
	// merged or closed.
	PullRequests []stackMember `json:"pull_requests"`
}

type stackMember struct {
	Number int `json:"number"`
	// State is "open" or "closed"; a merged member is closed with MergedAt set.
	State    string     `json:"state"`
	MergedAt *time.Time `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
}

// stackOf reads the native stack that contains the pull request, if any.
func (g *gh) stackOf(ctx context.Context, number int) (nativeStack, bool, error) {
	raw, err := g.read(ctx, fmt.Sprintf("%s/stacks?pull_request=%d", g.repoPath(), number))
	if err != nil {
		return nativeStack{}, false, err
	}
	var found []nativeStack
	if err := json.Unmarshal(raw, &found); err != nil {
		return nativeStack{}, false, fmt.Errorf("decode the stack of #%d: %w", number, err)
	}
	if len(found) == 0 {
		return nativeStack{}, false, nil
	}
	return found[0], true, nil
}

// add records, for each open pull request of a native stack on the queue's
// branch, the pull requests below it. A stack on any other branch is left out,
// so its upper pull requests are not admissible.
func (s stacks) add(native nativeStack, branch string) {
	if native.Base.Ref != branch {
		return
	}
	var below stack
	for _, member := range native.PullRequests {
		switch {
		case member.State == "open":
			if len(below.open)+len(below.closed) != 0 {
				s[member.Number] = below
			}
			parent := stackParent{number: member.Number, head: member.Head.SHA, branch: member.Head.Ref}
			below.open = append([]stackParent{parent}, below.open...)
		case member.MergedAt == nil:
			below.closed = append(slices.Clip(below.closed), member.Number)
		}
	}
}

// stacks reads the native stacks of snap's open pull requests. The caller
// passes any reading it has already acted on as known: it is not read again,
// and it decides what lies below its members whatever snap or another reading
// says.
func (g *gh) stacks(ctx context.Context, snap queueSnapshot, known ...nativeStack) (stacks, error) {
	result := stacks{}
	read := map[int]bool{}
	for _, native := range known {
		read[native.Number] = true
	}
	for _, pr := range snap.PRs {
		if pr.Stack == nil || read[pr.Stack.Number] {
			continue
		}
		native, ok, err := g.stackOf(ctx, pr.Number)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		read[native.Number] = true
		result.add(native, snap.Branch)
	}
	for _, native := range known {
		for _, member := range native.PullRequests {
			delete(result, member.Number)
		}
		result.add(native, snap.Branch)
	}
	return result, nil
}

// asyncMerge is the answer to a merge-async request and to its status reads.
type asyncMerge struct {
	Status  string `json:"status"`
	Details struct {
		Message string `json:"message"`
		UUID    string `json:"uuid"`
	} `json:"details"`
}

// mergeAsync asks GitHub, in one request, to add the last of prs and every
// unmerged pull request below it in its stack to the merge queue, and waits
// for GitHub to finish the request. prs lists the ones that will join, bottom
// first. A non-empty refusal says why GitHub queued nothing, which it does when
// the top head has moved or a required check has not passed.
func (g *gh) mergeAsync(ctx context.Context, prs []prResponse) (refusal string, err error) {
	// The queue takes each squash commit message from the pull request body,
	// so the bodies are final before the request.
	for _, pr := range prs {
		if err := g.prepareSquashBody(ctx, pr); err != nil {
			return "", err
		}
	}

	top := prs[len(prs)-1]
	path := fmt.Sprintf("%s/pulls/%d/merge-async", g.repoPath(), top.Number)
	// GitHub binds the request to a head only through "sha".
	raw, err := g.api(ctx, "--method", "PUT", path, "-f", "merge_action=merge_queue", "-f", "sha="+top.HeadRefOid)
	var status asyncMerge
	decodeErr := json.Unmarshal(raw, &status)
	switch {
	// A refused request is an HTTP error whose body says why.
	case decodeErr == nil && status.Status == "failed":
	case err != nil:
		return "", err
	case decodeErr != nil:
		return "", fmt.Errorf("decode the merge request of #%d: %w", top.Number, decodeErr)
	}

	if status.Status == "pending" {
		request := path + "/" + status.Details.UUID
		err := g.awaitReadback(ctx, func(ctx context.Context) (bool, error) {
			raw, err := g.api(ctx, request)
			if err != nil {
				return false, err
			}
			if err := json.Unmarshal(raw, &status); err != nil {
				return false, fmt.Errorf("decode the merge request status of #%d: %w", top.Number, err)
			}
			return status.Status != "pending", nil
		}, transientGH)
		if err != nil {
			return "", fmt.Errorf("read the merge request status of #%d: %w", top.Number, err)
		}
	}
	if status.Status != "enqueued" {
		return cmp.Or(status.Details.Message, "merge request "+status.Status), nil
	}
	return "", nil
}

// prepareSquashBody removes what must not reach the squash commit from the
// pull request body, and writes the body only when that changes it.
func (g *gh) prepareSquashBody(ctx context.Context, pr prResponse) error {
	body := queueadmission.StripStackFooter(pr.Body)
	if body == pr.Body {
		return nil
	}
	payload, err := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	if err != nil {
		return err
	}
	_, err = g.apiWithInput(ctx, string(payload), "--method", "PATCH", fmt.Sprintf("%s/pulls/%d", g.repoPath(), pr.Number), "--input", "-")
	return err
}
