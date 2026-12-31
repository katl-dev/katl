package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/handoff"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/operatorconsole"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestFailedFetchWaitsForConfiguration(t *testing.T) {
	source := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(source.Close)

	for name, input := range map[string]installer.BootInput{
		"bundle":   {NodeName: "cp-1", BundleURL: source.URL + "/cluster.katlcfg"},
		"manifest": {NodeName: "cp-1", ManifestURL: source.URL + "/cp-1.json", ManifestSHA256: strings.Repeat("a", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KATL_INSTALL_MEDIA_ROOT", t.TempDir())
			console := consoleHandoffPath
			consoleHandoffPath = filepath.Join(t.TempDir(), "handoff.json")
			t.Cleanup(func() { consoleHandoffPath = console })
			runDir := t.TempDir()

			ctx, cancel := context.WithCancel(context.Background())
			var stdout lockedBuffer
			done := make(chan error, 1)
			go func() { done <- runHandoff(ctx, runDir, "127.0.0.1:0", &stdout, &input) }()
			stopped := false
			t.Cleanup(func() {
				cancel()
				if !stopped {
					<-done
				}
			})

			endpoint := ""
			deadline := time.After(30 * time.Second)
			for endpoint == "" {
				for _, line := range strings.Split(stdout.String(), "\n") {
					if url, ok := strings.CutPrefix(line, "katlos-install waiting for config at "); ok {
						endpoint = strings.TrimSuffix(url, "/v1/config-bundle")
					}
				}
				select {
				case err := <-done:
					stopped = true
					t.Fatalf("installer stopped instead of waiting for configuration: %v\n%s", err, stdout.String())
				case <-deadline:
					t.Fatalf("installer did not announce:\n%s", stdout.String())
				case <-time.After(10 * time.Millisecond):
				}
			}

			status := getHandoffStatus(t, endpoint)
			if status.State != handoff.HandoffWaiting {
				t.Fatalf("state = %q, want %q", status.State, handoff.HandoffWaiting)
			}
			record := status.InstallStatus
			if record.State != installstatus.StateFailedBeforeMutation || !strings.Contains(record.LastError, "404") || !strings.Contains(record.RetryHint, "katlctl install apply") {
				t.Fatalf("install status = %+v, want the failed download with a retry command", record)
			}
			shown, err := installstatus.ReadFile(filepath.Join(runDir, "state", "status.json"))
			if err != nil {
				t.Fatal(err)
			}
			if shown.State != record.State || shown.LastError != record.LastError {
				t.Fatalf("console record = %+v, want the failure the API reports", shown)
			}
		})
	}
}

func getHandoffStatus(t *testing.T, endpoint string) handoff.HandoffStatus {
	t.Helper()
	response, err := http.Get(endpoint + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var status handoff.HandoffStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

var errNoAddress = errors.New("no non-loopback interface address found")

func TestConsoleStaysCurrentWhileWaitingForNetwork(t *testing.T) {
	runDir := t.TempDir()
	statusPath := filepath.Join(runDir, "state", "status.json")
	start := time.Now().UTC()
	writeConsoleInstallStatus(runDir, installstatus.New(installstatus.StateRunning, start), io.Discard)

	now := start
	waiter := handoffWaiter{
		detectHost: func() (string, error) {
			if now.Sub(start) < 30*time.Minute {
				return "", errNoAddress
			}
			return "192.0.2.10", nil
		},
		links: func() ([]handoffLink, error) { return nil, nil },
		now:   func() time.Time { return now },
		sleep: func(context.Context, time.Duration) error {
			now = now.Add(time.Second)
			return nil
		},
		alive: func(at time.Time) { refreshRunningStatus(runDir, at, io.Discard) },
		out:   io.Discard,
	}
	if _, err := waiter.wait(context.Background(), &net.TCPAddr{IP: net.IPv4zero, Port: 8080}); err != nil {
		t.Fatal(err)
	}

	var snapshot operatorconsole.Snapshot
	operatorconsole.Collector{
		Mode:       operatorconsole.ModeInstaller,
		Root:       t.TempDir(),
		StatusPath: statusPath,
		Now:        func() time.Time { return now },
		Interfaces: func() ([]net.Interface, error) { return nil, nil },
	}.Collect(&snapshot)
	if snapshot.StatusStale {
		t.Fatalf("console marked a waiting installer stale after %s", now.Sub(start))
	}
}
