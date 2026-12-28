package kubernetesrelease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/retry"
)

type upstreamRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// Discover selects the newest stable patch in each of the three newest minor
// branches, like the upstream support window. Existing artifacts are retained.
// Each listing page is retried while it fails transiently. The caller sets the
// overall deadline on ctx and the per-attempt timeout on client.
func Discover(ctx context.Context, client *http.Client, endpoint, token string) ([]string, error) {
	var releases []upstreamRelease
	for page := 1; ; page++ {
		if page > 20 {
			return nil, fmt.Errorf("upstream release listing exceeded 20 pages")
		}
		var batch []upstreamRelease
		var more bool
		backoff := retry.NewBackoff(500*time.Millisecond, 2*time.Second)
		err := backoff.DoAttempts(ctx, 3, func(ctx context.Context) error {
			var err error
			batch, more, err = releasePage(ctx, client, fmt.Sprintf("%s?per_page=100&page=%d", endpoint, page), token)
			return err
		}, transientListing)
		if err != nil {
			return nil, fmt.Errorf("discover Kubernetes releases: %w", err)
		}
		releases = append(releases, batch...)
		if !more {
			break
		}
	}
	return newestReleases(releases)
}

// releasePage reads one listing page and reports whether another follows.
func releasePage(ctx context.Context, client *http.Client, url, token string) ([]upstreamRelease, bool, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, false, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "katl-kubernetes-release")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, false, statusError(response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(retry.Body(response.Body), 8<<20))
	if err != nil {
		return nil, false, err
	}
	var batch []upstreamRelease
	if err := json.Unmarshal(data, &batch); err != nil {
		return nil, false, err
	}
	return batch, strings.Contains(response.Header.Get("Link"), `rel="next"`), nil
}

// statusError is a listing response other than 200.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

func transientListing(err error) bool {
	var status statusError
	if errors.As(err, &status) {
		return status == http.StatusTooManyRequests || status >= 500
	}
	// The client's per-attempt timeout matches context.DeadlineExceeded, which
	// retry.Transient excludes. The retry owner still stops at the deadline of
	// the caller's context.
	var timeout net.Error
	return retry.Transient(err) || errors.As(err, &timeout) && timeout.Timeout()
}

func newestReleases(releases []upstreamRelease) ([]string, error) {
	latest := map[int][3]int{}
	for _, release := range releases {
		if release.Draft || release.Prerelease {
			continue
		}
		version, err := parseVersion(release.Tag)
		if err != nil || version[0] != 1 {
			continue
		}
		previous, exists := latest[version[1]]
		if !exists || compareVersions(version, previous) > 0 {
			latest[version[1]] = version
		}
	}
	if len(latest) == 0 {
		return nil, fmt.Errorf("upstream returned no stable Kubernetes releases")
	}
	minors := make([]int, 0, len(latest))
	for minor := range latest {
		minors = append(minors, minor)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(minors)))
	if len(minors) > 3 {
		minors = minors[:3]
	}
	var versions []string
	for _, minor := range minors {
		v := latest[minor]
		versions = append(versions, fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]))
	}
	return versions, nil
}
