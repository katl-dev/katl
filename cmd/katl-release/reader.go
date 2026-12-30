package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/katl-dev/katl/internal/automationpr"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/releasebundle"
	"github.com/katl-dev/katl/internal/releaserecord"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/katl-dev/katl/internal/runstatus"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

// apiError is a failed gh command with the HTTP status gh reported, or
// status 0 when it reported none.
type apiError struct {
	status int
	// network is set for a failure without a status that never reached
	// GitHub, such as a refused connection or a timeout.
	network bool
	// auth is set when gh has no credentials.
	auth bool
	text string
}

func (e *apiError) Error() string { return e.text }

func notFound(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.status == 404
}

// transient reports whether a failed request may succeed when repeated: a
// network failure, a server error or a rate limit, but not a refusal, a
// missing gh or missing credentials.
func transient(err error) bool {
	var response *errcode.ErrorResponse
	if errors.As(err, &response) {
		return response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests
	}
	var operation *net.OpError
	var network net.Error
	if errors.As(err, &operation) || (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var api *apiError
	if !errors.As(err, &api) {
		return false
	}
	switch {
	case api.status == 0:
		return api.network
	case api.status >= 500, api.status == 429:
		return true
	}
	return api.status == 403 && strings.Contains(strings.ToLower(api.text), "rate limit")
}

var (
	// gh api prints "(HTTP 404)"; gh attestation prints "HTTP 404:".
	httpStatus = regexp.MustCompile(`\bHTTP ([0-9]{3})(?:\)|:)`)
	// networkFailure matches what gh and Go's HTTP client print when a request
	// gets no response.
	networkFailure = regexp.MustCompile(`(?i)error connecting to|dial tcp|i/o timeout|connection reset|connection refused|no such host|TLS handshake timeout|timeout awaiting response|context deadline exceeded|Client\.Timeout exceeded while awaiting headers|unexpected EOF`)
)

// ghAuthRequired is gh's exit status when it has no credentials.
const ghAuthRequired = 4

// ghRead runs gh api for one GET and classifies its failure from the status
// gh reports. With paginate, every page is read and returned as one array.
func ghRead(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
	args := []string{"api", endpoint}
	if paginate {
		args = append(args, "--paginate", "--slurp")
	}
	if accept != "" {
		args = append(args, "-H", "Accept: "+accept)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	return nil, ghFailure("gh api "+endpoint, err, stderr.String())
}

// ghFailure classifies a failed gh command from its exit status and what it
// printed on stderr: an *apiError with the HTTP status gh reported, or an
// error wrapping exec.ErrNotFound when gh is not installed.
func ghFailure(command string, err error, stderr string) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%s: install the GitHub CLI: %w", command, err)
	}
	message := strings.TrimSpace(stderr)
	text := fmt.Sprintf("%s: %v: %s", command, err, message)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == ghAuthRequired {
		return &apiError{auth: true, text: text + " (run gh auth login or set GH_TOKEN)"}
	}
	status := 0
	if match := httpStatus.FindStringSubmatch(message); match != nil {
		status, _ = strconv.Atoi(match[1])
	}
	return &apiError{status: status, network: status == 0 && networkFailure.MatchString(message), text: text}
}

// reader gathers the state machine's inputs from GitHub. Every read is
// retried with backoff while it fails transiently; a read that still fails
// fails the decision, because a missing answer is never "absent".
type reader struct {
	server, repository string
	read               func(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error)
	// provenance verifies the attestation of a published SHA256SUMS.
	provenance *provenance
	// self is the run making the decision, excluded from the active runs.
	self int64
	// gh runs the gh commands of the shared automation code; nil means gh
	// itself.
	gh automationpr.Runner
	// delay is the first retry delay; zero means the default.
	delay time.Duration
	// registry is the HTTP client for extension repositories; nil means one
	// that reaches the registry each repository name gives.
	registry *http.Client
}

const readAttempts = 6

func (r *reader) get(ctx context.Context, endpoint string, paginate bool, accept string) ([]byte, error) {
	return r.getWhere(ctx, endpoint, paginate, accept, transient)
}

func (r *reader) getWhere(ctx context.Context, endpoint string, paginate bool, accept string, retryable func(error) bool) ([]byte, error) {
	var body []byte
	err := r.retryWhere(ctx, retryable, func(ctx context.Context) error {
		var err error
		body, err = r.read(ctx, endpoint, paginate, accept)
		return err
	})
	return body, err
}

// retry runs one read with backoff while it fails transiently.
func (r *reader) retry(ctx context.Context, read func(context.Context) error) error {
	return r.retryWhere(ctx, transient, read)
}

func (r *reader) retryWhere(ctx context.Context, retryable func(error) bool, read func(context.Context) error) error {
	backoff := r.backoff()
	return backoff.DoAttempts(ctx, readAttempts, read, retryable)
}

// transientOrUnseen also retries a 404. GitHub's read replicas can lag behind
// the write that created a resource, so the sub-resource of a run or attempt
// that an earlier read returned may answer 404 for a short while.
func transientOrUnseen(err error) bool {
	var api *apiError
	return transient(err) || (errors.As(err, &api) && api.status == http.StatusNotFound)
}

func (r *reader) backoff() retry.Backoff {
	delay := r.delay
	if delay == 0 {
		delay = 2 * time.Second
	}
	return retry.NewBackoff(delay, 15*delay)
}

func (r *reader) repo(path string) string { return "repos/" + r.repository + "/" + path }

// decode reads one endpoint into value.
func (r *reader) decode(ctx context.Context, endpoint string, value any) error {
	body, err := r.get(ctx, endpoint, false, "")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, value); err != nil {
		return fmt.Errorf("decode %s: %w", endpoint, err)
	}
	return nil
}

func (r *reader) compare(ctx context.Context, base, head string) (string, error) {
	var comparison struct{ Status string }
	err := r.decode(ctx, r.repo("compare/"+base+"..."+head+"?per_page=1"), &comparison)
	return comparison.Status, err
}

// pages reads every page of a list endpoint; each page decodes into page,
// and collect receives it.
func pages[T any](ctx context.Context, r *reader, endpoint string, collect func(T)) error {
	return pagesWhere(ctx, r, endpoint, transient, collect)
}

// pagesWhere is pages with its own classification of retryable failures.
func pagesWhere[T any](ctx context.Context, r *reader, endpoint string, retryable func(error) bool, collect func(T)) error {
	body, err := r.getWhere(ctx, endpoint, true, "", retryable)
	if err != nil {
		return err
	}
	var all []T
	if err := json.Unmarshal(body, &all); err != nil {
		return fmt.Errorf("decode %s: %w", endpoint, err)
	}
	for _, page := range all {
		collect(page)
	}
	return nil
}

type gitRef struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA  string `json:"sha"`
		Type string `json:"type"`
	} `json:"object"`
}

// Read gathers the inputs for the version a ref names. A ref that names no
// release needs nothing more for its refusal.
func (r *reader) Read(ctx context.Context, ref, dispatch, retryReason string) (releasestate.Inputs, error) {
	in := releasestate.Inputs{
		Server: r.server, Repository: r.repository, Ref: ref, Dispatch: dispatch, Retry: retryReason,
		Statuses: map[string][]releasestate.Status{}, Attempts: map[runstatus.Attempt]releasestate.Attempt{},
		Attestations: map[string][]releasestate.Attestation{}, Releases: map[string]releasestate.Release{},
		Ancestry: map[[2]string]bool{},
	}
	version, ok := releasestate.ParseRef(ref)
	if !ok {
		return in, nil
	}
	defer r.provenance.close()
	head, err := r.refCommit(ctx, releasestate.Ref(version))
	if err != nil {
		return in, err
	}
	in.Head = head
	if in.Head == "" {
		return in, nil
	}

	tags, err := r.refs(ctx, "tags/"+version.Tag())
	if err != nil {
		return in, err
	}
	for _, tag := range tags {
		name := strings.TrimPrefix(tag.Ref, "refs/tags/")
		if !releasestate.IsVersionTag(version, name) {
			continue
		}
		commit, err := r.peel(ctx, tag)
		if err != nil {
			return in, err
		}
		in.Tags = append(in.Tags, releasestate.Tag{Name: name, Commit: commit})
	}
	for _, pair := range releasestate.AncestryQueries(version, in.Head, in.Tags) {
		in.Ancestry[pair], err = r.isAncestor(ctx, pair[0], pair[1])
		if err != nil {
			return in, err
		}
	}

	if err := r.records(ctx, version, &in); err != nil {
		return in, err
	}
	if err := r.releases(ctx, version, &in); err != nil {
		return in, err
	}
	if err := r.active(ctx, version, &in); err != nil {
		return in, err
	}
	in.ExtensionReferences, err = r.extensions(ctx, version, in.Head)
	return in, err
}

func (r *reader) refCommit(ctx context.Context, name string) (string, error) {
	refs, err := r.refs(ctx, strings.TrimPrefix(name, "refs/"))
	if err != nil {
		return "", err
	}
	for _, ref := range refs {
		if ref.Ref == name {
			commit, err := r.peel(ctx, ref)
			if err == nil && !fullSHA.MatchString(commit) {
				return "", fmt.Errorf("%s has no full commit SHA", name)
			}
			return commit, err
		}
	}
	return "", nil
}

func (r *reader) isAncestor(ctx context.Context, ancestor, head string) (bool, error) {
	// GitHub compares base...head: "ahead" means head descends from base.
	status, err := r.compare(ctx, ancestor, head)
	if err != nil {
		return false, err
	}
	switch status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	default:
		return false, fmt.Errorf("GitHub returned unknown comparison status %q for %s...%s", status, ancestor, head)
	}
}

// refs lists the refs that start with the prefix; GitHub matches by prefix,
// so callers keep only exact names.
func (r *reader) refs(ctx context.Context, prefix string) ([]gitRef, error) {
	var refs []gitRef
	err := pages(ctx, r, r.repo("git/matching-refs/"+prefix+"?per_page=100"), func(page []gitRef) { refs = append(refs, page...) })
	return refs, err
}

// peel follows annotated tags to the commit.
func (r *reader) peel(ctx context.Context, ref gitRef) (string, error) {
	object := ref.Object
	for range 8 {
		if object.Type == "commit" {
			return object.SHA, nil
		}
		if object.Type != "tag" {
			return "", fmt.Errorf("%s points to a %s, not a commit", ref.Ref, object.Type)
		}
		var tag struct {
			Object struct {
				SHA  string `json:"sha"`
				Type string `json:"type"`
			} `json:"object"`
		}
		if err := r.decode(ctx, r.repo("git/tags/"+object.SHA), &tag); err != nil {
			return "", err
		}
		object.SHA, object.Type = tag.Object.SHA, tag.Object.Type
	}
	return "", fmt.Errorf("%s does not peel to a commit", ref.Ref)
}

// restStatus is a commit status as REST lists it, with its creator.
type restStatus struct {
	releaserecord.Status
	Creator struct {
		Login string `json:"login"`
		ID    int    `json:"id"`
		Type  string `json:"type"`
	} `json:"creator"`
}

// records reads every status of the tagged commits and the run attempts that
// release records name.
func (r *reader) records(ctx context.Context, version releaseversion.Version, in *releasestate.Inputs) error {
	var commits []string
	for _, tag := range in.Tags {
		if !slices.Contains(commits, tag.Commit) {
			commits = append(commits, tag.Commit)
		}
	}
	prefix := releaserecord.Context(version.String())
	for _, commit := range commits {
		var listed []restStatus
		if err := pages(ctx, r, r.repo("commits/"+commit+"/statuses?per_page=100"), func(page []restStatus) { listed = append(listed, page...) }); err != nil {
			return err
		}
		for _, raw := range listed {
			if raw.Context != prefix && !strings.HasPrefix(raw.Context, prefix+"-rc.") {
				continue
			}
			status := releasestate.Status{Context: raw.Context, TargetURL: raw.TargetURL,
				Creator: runstatus.RESTCreator(raw.Creator.Login, raw.Creator.Type, raw.Creator.ID)}
			parsed, err := releaserecord.Parse(raw.Status)
			if err != nil {
				status.Problem = err.Error()
			} else {
				status.Record = &releasestate.Record{Tag: "v" + parsed.Version, Phase: releasestate.Phase(parsed.Phase), Digest: parsed.Digest,
					Attempt: runstatus.Attempt{Run: parsed.Run.ID, Number: parsed.Run.Attempt}}
			}
			in.Statuses[commit] = append(in.Statuses[commit], status)
			// Only a record of a run in this repository names an attempt to read.
			if status.Record == nil || !status.Creator.IsActionsBot() || parsed.Run.Server != r.server || parsed.Run.Repository != r.repository {
				continue
			}
			if err := r.attempt(ctx, status.Record.Attempt, in); err != nil {
				return err
			}
		}
	}
	return nil
}

// attempt reads a run attempt with its jobs and the artifacts it uploaded.
// An attempt that does not exist leaves the status unverified rather than
// failing the read, so a status naming a made-up run cannot block the
// release.
func (r *reader) attempt(ctx context.Context, attempt runstatus.Attempt, in *releasestate.Inputs) error {
	if _, done := in.Attempts[attempt]; done {
		return nil
	}
	get := func(ctx context.Context, endpoint string) ([]byte, error) { return r.get(ctx, endpoint, false, "") }
	run, err := runstatus.Read(ctx, get, r.repository, attempt)
	if notFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	read := releasestate.Attempt{Run: run}
	jobs, complete, err := r.listAttemptJobs(ctx, attempt)
	if err != nil {
		return err
	}
	read.Jobs, read.JobsComplete = jobs, complete
	artifacts, err := r.attemptArtifacts(ctx, attempt, run.StartedAt)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts {
		read.Artifacts = append(read.Artifacts, artifact.Name)
	}
	in.Attempts[attempt] = read
	return nil
}

type attemptArtifact struct {
	artifact
	CreatedAt   time.Time `json:"created_at"`
	WorkflowRun struct {
		ID int64 `json:"id"`
	} `json:"workflow_run"`
}

func (r *reader) attemptArtifacts(ctx context.Context, attempt runstatus.Attempt, startedAt time.Time) ([]attemptArtifact, error) {
	get := func(ctx context.Context, endpoint string) ([]byte, error) { return r.get(ctx, endpoint, false, "") }
	// GitHub lists a run's artifacts without the attempt that uploaded them.
	// Attempts of one run follow each other, so an attempt's artifacts are
	// those created from its start until the next attempt starts. Without
	// either start the bounds are unknown, and guessing them could credit an
	// attempt with another's bundle.
	if startedAt.IsZero() {
		return nil, fmt.Errorf("run attempt %s has no start time, so its artifacts cannot be attributed", attempt)
	}
	next := runstatus.Attempt{Run: attempt.Run, Number: attempt.Number + 1}
	var until time.Time
	following, err := runstatus.Read(ctx, get, r.repository, next)
	switch {
	case notFound(err):
	case err != nil:
		return nil, err
	case following.StartedAt.IsZero():
		return nil, fmt.Errorf("run attempt %s has no start time, so the artifacts of %s cannot be attributed", next, attempt)
	default:
		until = following.StartedAt
	}

	var artifacts []attemptArtifact
	type artifactsPage struct {
		Artifacts []attemptArtifact `json:"artifacts"`
	}
	err = pagesWhere(ctx, r, r.repo(fmt.Sprintf("actions/runs/%d/artifacts?per_page=100", attempt.Run)), transientOrUnseen, func(page artifactsPage) {
		for _, artifact := range page.Artifacts {
			if artifact.WorkflowRun.ID == attempt.Run && !artifact.CreatedAt.Before(startedAt) &&
				(until.IsZero() || artifact.CreatedAt.Before(until)) {
				artifacts = append(artifacts, artifact)
			}
		}
	})
	return artifacts, err
}

type restRelease struct {
	ID         int64              `json:"id"`
	TagName    string             `json:"tag_name"`
	Draft      bool               `json:"draft"`
	Prerelease bool               `json:"prerelease"`
	HTMLURL    string             `json:"html_url"`
	Assets     []restReleaseAsset `json:"assets"`
}

type restReleaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

func (a restReleaseAsset) asset() releasestate.Asset {
	return releasestate.Asset{Name: a.Name, Uploaded: a.State == "uploaded", Digest: a.Digest}
}

func (r *reader) releaseList(ctx context.Context) ([]restRelease, error) {
	var listed []restRelease
	err := pages(ctx, r, r.repo("releases?per_page=100"), func(page []restRelease) { listed = append(listed, page...) })
	return listed, err
}

func (r *reader) assetContent(ctx context.Context, id int64) ([]byte, error) {
	return r.get(ctx, r.repo(fmt.Sprintf("releases/assets/%d", id)), false, "application/octet-stream")
}

// releases reads the published releases of the version's tags, with the
// content of each one's SHA256SUMS, and verifies the attestation of a
// SHA256SUMS that a qualified record names.
func (r *reader) releases(ctx context.Context, version releaseversion.Version, in *releasestate.Inputs) error {
	listed, err := r.releaseList(ctx)
	if err != nil {
		return err
	}
	for _, release := range listed {
		tag := slices.IndexFunc(in.Tags, func(tag releasestate.Tag) bool { return tag.Name == release.TagName })
		if release.Draft || tag < 0 {
			continue
		}
		read := releasestate.Release{URL: release.HTMLURL, Prerelease: release.Prerelease}
		for _, asset := range release.Assets {
			read.Assets = append(read.Assets, asset.asset())
			if asset.Name != "SHA256SUMS" || asset.State != "uploaded" {
				continue
			}
			body, err := r.assetContent(ctx, asset.ID)
			if err != nil {
				return err
			}
			// Unreadable sums cannot match a record; the release then reads as
			// contradicting it.
			if sums, err := releasebundle.DecodeChecksums(body); err == nil {
				read.Sums = sums
			}
			if err := r.attest(ctx, version, in, in.Tags[tag], asset.Digest, body); err != nil {
				return err
			}
		}
		in.Releases[release.TagName] = read
	}
	return nil
}

// attest verifies the attestation of a published SHA256SUMS when a qualified
// record of its tag, on the tag's commit, names its digest. Only such a
// release can match a record, so no other attestation is read.
func (r *reader) attest(ctx context.Context, version releaseversion.Version, in *releasestate.Inputs, tag releasestate.Tag, assetDigest string, sums []byte) error {
	digest, ok := strings.CutPrefix(assetDigest, "sha256:")
	if !ok {
		return nil
	}
	if _, done := in.Attestations[digest]; done {
		return nil
	}
	named := slices.ContainsFunc(in.Statuses[tag.Commit], func(status releasestate.Status) bool {
		record := status.Record
		return record != nil && status.Creator.IsActionsBot() && record.Tag == tag.Name &&
			record.Phase == releasestate.Qualified && record.Digest == digest
	})
	if !named {
		return nil
	}

	file, err := os.CreateTemp("", "katl-release-SHA256SUMS-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(sums)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	// Every failure stops the read: a SHA256SUMS that was not verified must
	// read neither as unpublished nor as contradicting its record.
	unverifiable := func(err error) error {
		return fmt.Errorf("could not verify the attestation of the published SHA256SUMS of %s, because GitHub, Sigstore or gh failed; try again: %w", tag.Name, err)
	}
	ref := releasestate.Ref(version)
	var out []byte
	err = r.retry(ctx, func(context.Context) error {
		var err error
		out, err = r.provenance.verify(file.Name(), ref, tag.Commit)
		return err
	})
	if errors.Is(err, errUnattested) {
		return fmt.Errorf("the published SHA256SUMS of %s has no valid attestation from %s at %s on %s; do not publish anything for it, and investigate how the release was created: %w",
			tag.Name, path.Base(workflow), tag.Commit, ref, err)
	}
	if err != nil {
		return unverifiable(err)
	}
	var verified []struct {
		VerificationResult struct {
			Signature struct {
				Certificate struct {
					BuildSignerURI         string `json:"buildSignerURI"`
					BuildConfigURI         string `json:"buildConfigURI"`
					RunInvocationURI       string `json:"runInvocationURI"`
					SourceRepositoryDigest string `json:"sourceRepositoryDigest"`
					SourceRepositoryRef    string `json:"sourceRepositoryRef"`
				} `json:"certificate"`
			} `json:"signature"`
			Statement struct {
				Subject []struct {
					Digest struct {
						SHA256 string `json:"sha256"`
					} `json:"digest"`
				} `json:"subject"`
			} `json:"statement"`
		} `json:"verificationResult"`
	}
	if err := json.Unmarshal(out, &verified); err != nil {
		return unverifiable(fmt.Errorf("decode gh attestation verify output: %w", err))
	}
	in.Attestations[digest] = []releasestate.Attestation{}
	for _, result := range verified {
		certificate := result.VerificationResult.Signature.Certificate
		attestation := releasestate.Attestation{
			SignerWorkflow: certificate.BuildSignerURI, ConfigWorkflow: certificate.BuildConfigURI,
			Invocation: certificate.RunInvocationURI, SourceDigest: certificate.SourceRepositoryDigest,
			SourceRef: certificate.SourceRepositoryRef,
		}
		for _, subject := range result.VerificationResult.Statement.Subject {
			attestation.Subjects = append(attestation.Subjects, subject.Digest.SHA256)
		}
		in.Attestations[digest] = append(in.Attestations[digest], attestation)
	}
	return nil
}

type restRun struct {
	runstatus.Run
	DisplayTitle string    `json:"display_title"`
	HTMLURL      string    `json:"html_url"`
	CreatedAt    time.Time `json:"created_at"`
	// Actor started the run; a re-run keeps it.
	Actor struct {
		Login, Type string
		ID          int
	} `json:"actor"`
}

type restJob = releasestate.Job

func (r *reader) jobs(ctx context.Context, attempt runstatus.Attempt) ([]restJob, error) {
	jobs, _, err := r.listAttemptJobs(ctx, attempt)
	return jobs, err
}

func (r *reader) listAttemptJobs(ctx context.Context, attempt runstatus.Attempt) ([]restJob, bool, error) {
	type jobsPage struct {
		Total *int      `json:"total_count"`
		Jobs  []restJob `json:"jobs"`
	}
	var jobs []restJob
	total, complete := -1, true
	endpoint := runstatus.AttemptEndpoint(r.repository, attempt) + "/jobs?per_page=100"
	err := pagesWhere(ctx, r, endpoint, transientOrUnseen, func(page jobsPage) {
		jobs = append(jobs, page.Jobs...)
		if page.Total == nil || page.Jobs == nil || (total >= 0 && *page.Total != total) {
			complete = false
			return
		}
		total = *page.Total
	})
	return jobs, complete && total == len(jobs), err
}

func (r *reader) workflowRuns(ctx context.Context, workflow, branch, filter string) ([]restRun, error) {
	endpoint := r.repo(fmt.Sprintf("actions/workflows/%s/runs?branch=%s&%s&per_page=100",
		url.PathEscape(path.Base(workflow)), url.QueryEscape(branch), filter))
	var runs []restRun
	type runsPage struct {
		Runs []restRun `json:"workflow_runs"`
	}
	err := pages(ctx, r, endpoint, func(page runsPage) { runs = append(runs, page.Runs...) })
	return runs, err
}

// active finds the oldest other Release run on the branch that is working,
// and whether it waits for approval in the release environment.
func (r *reader) active(ctx context.Context, version releaseversion.Version, in *releasestate.Inputs) error {
	var oldest *restRun
	for _, status := range []string{"queued", "in_progress", "waiting", "requested"} {
		runs, err := r.workflowRuns(ctx, releasestate.ReleaseWorkflow, releasestate.Branch(version), "status="+status)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.ID != r.self && (oldest == nil || run.CreatedAt.Before(oldest.CreatedAt)) {
				oldest = &run
			}
		}
	}
	if oldest == nil {
		return nil
	}
	pending, err := r.approvalPending(ctx, oldest.ID)
	if err != nil {
		return err
	}
	in.Active = &releasestate.ActiveRun{URL: oldest.HTMLURL, ApprovalPending: pending}
	return nil
}

func (r *reader) approvalPending(ctx context.Context, runID int64) (bool, error) {
	var pending []struct {
		Environment struct {
			Name string `json:"name"`
		} `json:"environment"`
	}
	if err := r.decode(ctx, r.repo(fmt.Sprintf("actions/runs/%d/pending_deployments", runID)), &pending); err != nil {
		return false, err
	}
	for _, deployment := range pending {
		if deployment.Environment.Name == releasestate.ReleaseEnvironment {
			return true, nil
		}
	}
	return false, nil
}

// extensions lists the references of the extension bundles published for the
// final version: the release tags of the repository that each release
// extension recipe at the commit names. It also lists the
// extension SDK image's tag for the version. Publication pushes to those
// repositories, and the SDK image is not reproducible, so a rebuilt final
// could not replace either; this reads exactly where a final build would
// publish.
func (r *reader) extensions(ctx context.Context, version releaseversion.Version, commit string) ([]string, error) {
	repositories, err := r.extensionRepositories(ctx, commit)
	if err != nil {
		return nil, err
	}
	var references []string
	for _, repository := range repositories {
		published, err := r.releaseTags(ctx, repository, func(tag string) bool {
			return extensionrelease.IsReleaseTagOf(tag, version.String())
		})
		if err != nil {
			return nil, err
		}
		references = append(references, published...)
	}

	// The SDK's tag is the version itself; its candidates' tags are not the final's.
	sdk, err := r.releaseTags(ctx, releasestate.ExtensionSDK(commit).Repository, func(tag string) bool {
		return tag == version.String()
	})
	if err != nil {
		return nil, err
	}
	return append(references, sdk...), nil
}

// extensionRepositories reads the repositories of the release extension
// recipes at the commit. An extension without a recipe is not released.
func (r *reader) extensionRepositories(ctx context.Context, commit string) ([]string, error) {
	var entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	err := r.decode(ctx, r.repo("contents/"+extensionrelease.RecipeDirectory+"?ref="+commit), &entries)
	if notFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var repositories []string
	for _, entry := range entries {
		if entry.Type != "dir" {
			continue
		}
		recipePath := extensionrelease.RecipePath(entry.Name)
		recipe, err := r.get(ctx, r.repo("contents/"+recipePath+"?ref="+commit), false, "application/vnd.github.raw")
		if notFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		repository, err := extensionrelease.RecipeRepository(recipe)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", recipePath, commit, err)
		}
		repositories = append(repositories, repository)
	}
	return repositories, nil
}

// releaseTags lists the references of the repository's tags that belong to
// the final version, as belongs decides, each pinned by the manifest digest the tag resolves to.
// Extension packages are public, so the registry is read anonymously and
// needs no GitHub token. A repository the registry does not know, or one it
// refuses an anonymous pull token for, has published nothing.
func (r *reader) releaseTags(ctx context.Context, name string, belongs func(tag string) bool) ([]string, error) {
	client := r.registry
	if client == nil {
		client = &http.Client{Timeout: time.Minute}
	}
	repository, err := payloadbundle.NewRepository(name, client, false)
	if err != nil {
		return nil, err
	}

	var references []string
	err = r.retry(ctx, func(ctx context.Context) error {
		references = nil
		var tags []string
		err := repository.Tags(ctx, "", func(page []string) error {
			for _, tag := range page {
				if belongs(tag) {
					tags = append(tags, tag)
				}
			}
			return nil
		})
		if unknownRepository(err) || tokenDenied(err) {
			return nil
		}
		if err != nil {
			return registryFailure(name, err)
		}
		for _, tag := range tags {
			descriptor, err := repository.Resolve(ctx, tag)
			if err != nil {
				return registryFailure(name+":"+tag, err)
			}
			references = append(references, name+":"+tag+"@"+descriptor.Digest.String())
		}
		return nil
	})
	return references, err
}

// unknownRepository reports whether the registry answered that it has no such
// repository, from its token endpoint or its tag list.
func unknownRepository(err error) bool {
	var response *errcode.ErrorResponse
	if !errors.As(err, &response) {
		return false
	}
	if response.StatusCode == http.StatusNotFound {
		return true
	}
	return slices.ContainsFunc(response.Errors, func(e errcode.Error) bool { return e.Code == errcode.ErrorCodeNameUnknown })
}

// tokenDenied reports whether the registry's token endpoint refused an
// anonymous pull token for the repository. ghcr.io answers a package that was
// never published exactly as it answers a private one. A never-published
// extension must not block release decisions, and publication refuses to
// overwrite a tag with different content, so the refusal counts as "not
// published". The auth client reports a failed token fetch as an error
// response for the realm's URL, while every registry API request is under
// /v2/, so a refusal from the registry API itself still fails the read.
func tokenDenied(err error) bool {
	var response *errcode.ErrorResponse
	return errors.As(err, &response) && response.StatusCode == http.StatusForbidden &&
		response.URL != nil && !strings.HasPrefix(response.URL.Path, "/v2/")
}

// registryFailure explains a registry read that has no answer.
func registryFailure(name string, err error) error {
	var response *errcode.ErrorResponse
	if errors.As(err, &response) && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
		return fmt.Errorf("read the published tags of %s: the registry refused an anonymous read, so the package is not public; make it public: %w", name, err)
	}
	return fmt.Errorf("read the published tags of %s: %w", name, err)
}
