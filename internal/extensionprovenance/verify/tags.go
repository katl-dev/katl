package verify

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/retry"
)

const githubTagsURL = "https://api.github.com/repos/" + extensionprovenance.WorkflowRepository +
	"/git/matching-refs/tags/" + extensionprovenance.WorkflowTagPrefix + "v"

const githubTagsPageSize = 100

type cachedTags struct {
	ETag string            `json:"etag,omitempty"`
	Tags map[string]string `json:"tags"`
}

type gitRef struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA  string `json:"sha"`
		Type string `json:"type"`
	} `json:"object"`
}

type httpStatusError int

func (s httpStatusError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", s) }

func releasedTags(ctx context.Context, client *http.Client, endpoint, cacheDir string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	var cachePath string
	var cached cachedTags
	if cacheDir != "" {
		cachePath = filepath.Join(cacheDir, "extension-workflow-tags.json")
		if data, err := os.ReadFile(cachePath); err == nil {
			if err := json.Unmarshal(data, &cached); err != nil {
				cached = cachedTags{}
			}
		}
	}
	first, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	query := first.Query()
	query.Set("per_page", strconv.Itoa(githubTagsPageSize))
	first.RawQuery = query.Encode()
	tags := make(map[string]string)
	seen := make(map[string]bool)
	var etag string
	for page := first; page != nil; {
		if seen[page.String()] {
			return nil, fmt.Errorf("GitHub repeated a workflow tag page")
		}
		seen[page.String()] = true

		conditional := ""
		if page == first && cached.Tags != nil {
			conditional = cached.ETag
		}
		var result tagPage
		err := retryLookup(ctx, func(ctx context.Context) error {
			var err error
			result, err = fetchTagPage(ctx, client, page, conditional)
			return err
		})
		if err != nil {
			return nil, err
		}
		if result.notModified {
			return cached.Tags, nil
		}
		for _, ref := range result.refs {
			tag, ok := strings.CutPrefix(ref.Ref, "refs/tags/")
			_, shaErr := hex.DecodeString(ref.Object.SHA)
			if !ok || !strings.HasPrefix(tag, extensionprovenance.WorkflowTagPrefix+"v") ||
				ref.Object.Type != "commit" || len(ref.Object.SHA) != 40 || shaErr != nil {
				return nil, fmt.Errorf("workflow tag %q is not a lightweight commit tag", ref.Ref)
			}
			if previous, exists := tags[tag]; exists && previous != ref.Object.SHA {
				return nil, fmt.Errorf("GitHub returned conflicting commits for workflow tag %q", tag)
			}
			tags[tag] = ref.Object.SHA
		}
		if page == first && result.next == nil && len(result.refs) < githubTagsPageSize {
			// A full first page can gain a second page without changing its ETag.
			etag = result.etag
		}
		page = result.next
	}

	if cachePath != "" {
		if data, err := json.Marshal(cachedTags{ETag: etag, Tags: tags}); err == nil {
			_ = persistedrecord.WriteFileAtomic(cachePath, data, 0o600)
		}
	}
	return tags, nil
}

type tagPage struct {
	refs        []gitRef
	next        *url.URL
	etag        string
	notModified bool
}

func fetchTagPage(ctx context.Context, client *http.Client, page *url.URL, etag string) (tagPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, page.String(), nil)
	if err != nil {
		return tagPage{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "katlctl")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := retry.Client(client).Do(req)
	if err != nil {
		return tagPage{}, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotModified && etag != "":
		return tagPage{notModified: true}, nil
	case resp.StatusCode != http.StatusOK:
		return tagPage{}, httpStatusError(resp.StatusCode)
	}
	const maxPageBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return tagPage{}, err
	}
	if len(data) > maxPageBytes {
		return tagPage{}, fmt.Errorf("GitHub workflow tag page exceeds %d bytes", maxPageBytes)
	}
	result := tagPage{etag: resp.Header.Get("ETag")}
	if err := json.Unmarshal(data, &result.refs); err != nil {
		return tagPage{}, err
	}
	if result.refs == nil {
		return tagPage{}, fmt.Errorf("GitHub workflow tag page is not an array")
	}
	result.next, err = nextTagPage(page, resp.Header.Values("Link"))
	return result, err
}

func nextTagPage(page *url.URL, links []string) (*url.URL, error) {
	for _, line := range links {
		for link := range strings.SplitSeq(line, ",") {
			target, relation, ok := strings.Cut(strings.TrimSpace(link), ">")
			if !ok || !strings.Contains(relation, `rel="next"`) {
				continue
			}
			target, ok = strings.CutPrefix(target, "<")
			next, err := page.Parse(target)
			if !ok || err != nil || next.Host != page.Host || next.Scheme != page.Scheme || next.User != nil {
				return nil, fmt.Errorf("invalid next link in GitHub workflow tag listing")
			}
			return next, nil
		}
	}
	return nil, nil
}
