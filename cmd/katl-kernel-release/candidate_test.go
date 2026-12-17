package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/kernelrelease"
)

func TestCandidateOrigins(t *testing.T) {
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })

	for _, tc := range []struct{ repository, origin string }{
		{"fedora", "https://dl.fedoraproject.org/pub/fedora/linux/releases/44/Everything/x86_64/os/Packages/k/"},
		{"updates", "https://dl.fedoraproject.org/pub/fedora/linux/updates/44/Everything/x86_64/Packages/k/"},
	} {
		t.Run(tc.repository, func(t *testing.T) {
			fakeCaptureTools(t)
			t.Setenv("KATL_TEST_REPOSITORY", tc.repository)

			files := []string{
				"kernel-core-7.2.11-200.fc44.x86_64.rpm",
				"kernel-modules-7.2.11-200.fc44.x86_64.rpm",
				"kernel-modules-core-7.2.11-200.fc44.x86_64.rpm",
				"kernel-devel-7.2.11-200.fc44.x86_64.rpm",
			}
			requests := make(map[string]int)
			for _, file := range files {
				requests[tc.origin+file] = 0
			}
			http.DefaultTransport = captureTransport(func(request *http.Request) (*http.Response, error) {
				url := request.URL.String()
				if _, ok := requests[url]; !ok {
					return nil, fmt.Errorf("unexpected capture origin %s", url)
				}
				requests[url]++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(request.URL.Path)), Header: make(http.Header)}, nil
			})

			output := t.TempDir()
			args := []string{"candidate", "--fedora-release", "44", "--kernel-release", "7.2.11-200.fc44.x86_64", "--output", output}
			var stderr bytes.Buffer
			if err := run(context.Background(), args, io.Discard, &stderr); err != nil {
				t.Fatalf("candidate: %v\n%s", err, stderr.String())
			}

			lock, err := kernelrelease.Read(filepath.Join(output, "lock.json"))
			if err != nil {
				t.Fatal(err)
			}
			for i, pkg := range lock.Packages {
				if pkg.SourceURL != tc.origin+files[i] || requests[pkg.SourceURL] != 1 {
					t.Fatalf("captured origin %q, requests %v", pkg.SourceURL, requests)
				}
			}
		})
	}
}

func TestCandidateRetriesTransientFailures(t *testing.T) {
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	queries := fakeCaptureTools(t)
	location := "https://packages.invalid/package.rpm"
	t.Setenv("KATL_TEST_LOCATION", location)
	t.Setenv("KATL_TEST_FAILED_QUERIES", "1")

	requests := make(map[string]int)
	http.DefaultTransport = captureTransport(func(request *http.Request) (*http.Response, error) {
		if deadline, ok := request.Context().Deadline(); !ok || time.Until(deadline) > captureTimeout {
			return nil, fmt.Errorf("download is outside the capture deadline")
		}
		url := request.URL.String()
		requests[url]++
		status := http.StatusOK
		if requests[url] == 1 {
			status = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(fmt.Sprint(url, requests[url]))), Header: make(http.Header)}, nil
	})

	args := []string{"candidate", "--flavour", "lts", "--fedora-release", "44", "--kernel-release", "7.2.11-200.fc44.x86_64", "--output", t.TempDir()}
	if err := run(context.Background(), args, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	// The signing key fails once, then each of the four packages shares one
	// location, whose first request fails.
	key := "https://download.copr.fedorainfracloud.org/results/kwizart/kernel-longterm-6.18/pubkey.gpg"
	if want := map[string]int{key: 2, location: 5}; !maps.Equal(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
	// Discovery and four package queries, one of which fails once.
	data, err := os.ReadFile(queries)
	if got := strings.Count(string(data), "\n"); err != nil || got != 6 {
		t.Fatalf("made %d queries, %v; want 6", got, err)
	}
}

func TestCandidateFailures(t *testing.T) {
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })

	for _, tc := range []struct {
		name          string
		failedQueries string
		keyBytes      int
		wantError     string
		wantQueries   int
		wantRequests  int
	}{
		{name: "repository stays unavailable", failedQueries: "100", wantError: "query kernel RPMs", wantQueries: 3},
		{name: "oversized signing key", keyBytes: 1024*1024 + 1, wantError: "exceeds 1048576 bytes", wantQueries: 1, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := fakeCaptureTools(t)
			t.Setenv("KATL_TEST_FAILED_QUERIES", tc.failedQueries)
			var requests int
			http.DefaultTransport = captureTransport(func(*http.Request) (*http.Response, error) {
				requests++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("k", tc.keyBytes))), Header: make(http.Header)}, nil
			})

			output := t.TempDir()
			args := []string{"candidate", "--flavour", "lts", "--fedora-release", "44", "--kernel-release", "7.2.11-200.fc44.x86_64", "--output", output}
			err := run(context.Background(), args, io.Discard, io.Discard)

			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("candidate = %v, want %q", err, tc.wantError)
			}
			data, err := os.ReadFile(queries)
			if got := strings.Count(string(data), "\n"); err != nil || got != tc.wantQueries || requests != tc.wantRequests {
				t.Fatalf("made %d queries and %d requests, %v; want %d and %d", got, requests, err, tc.wantQueries, tc.wantRequests)
			}
			if _, err := os.Stat(filepath.Join(output, "lock.json")); !os.IsNotExist(err) {
				t.Fatalf("failed capture left a lock: %v", err)
			}
		})
	}
}

// fakeCaptureTools puts package tool stand-ins that resolve one kernel build on
// PATH, and returns the file that gains a line for each repository query.
func fakeCaptureTools(t *testing.T) string {
	t.Helper()
	t.Chdir("../..")
	bin := t.TempDir()
	commands := map[string]string{
		"dnf5": `#!/usr/bin/env bash
set -eu
# Model a box where DNF cannot write to the system paths.
cache=
system_cache=
log=
persist=
for arg; do
  case "$arg" in
    --setopt=cachedir=*) cache="${arg#*=cachedir=}" ;;
    --setopt=system_cachedir=*) system_cache="${arg#*=system_cachedir=}" ;;
    --setopt=logdir=*) log="${arg#*=logdir=}" ;;
    --setopt=persistdir=*) persist="${arg#*=persistdir=}" ;;
  esac
done
if [[ ! -d "$cache" || ! -d "$system_cache" || ! -d "$log" || ! -d "$persist" ]]; then
  echo "cannot write DNF repository state to system paths" >&2
  exit 1
fi
touch "$cache/metadata" "$system_cache/metadata" "$log/dnf5.log" "$persist/repos"

echo query >> "$KATL_TEST_QUERIES"
if (( $(wc -l < "$KATL_TEST_QUERIES") <= ${KATL_TEST_FAILED_QUERIES:-0} )); then
  exit 1
fi
selector="${!#}"
name="${selector%-7.2.11-200.fc44.x86_64}"
if [[ "$*" == *'%{repoid}'* ]]; then
  printf '%s\t%s-0:7.2.11-200.fc44.x86_64\t%s\t%s\n' "$name" "$name" "${KATL_TEST_LOCATION:-http://mirror.invalid/package.rpm}" "${KATL_TEST_REPOSITORY:-copr}"
else
  printf '%s\t%s-0:7.2.11-200.fc44.x86_64\t7.2.11-200.fc44.x86_64\thttp://mirror.invalid/package.rpm\n' "$name" "$name"
fi
`,
		"rpmkeys": "#!/bin/sh\nexit 0\n",
		"rpm": `#!/usr/bin/env bash
set -eu
file="${!#}"
file="${file##*/}"
printf '%s-0:7.2.11-200.fc44.x86_64' "${file%-7.2.11-200.fc44.x86_64.rpm}"
`,
	}
	for name, script := range commands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	queries := filepath.Join(bin, "queries")
	t.Setenv("KATL_TEST_QUERIES", queries)
	return queries
}

type captureTransport func(*http.Request) (*http.Response, error)

func (transport captureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}
