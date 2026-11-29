//go:build linux

package vmtest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type timedNotify struct {
	at    time.Duration
	event notifyEvent
}

func TestAwaitAgent(t *testing.T) {
	active := func(at time.Duration, unit string) timedNotify {
		return timedNotify{at: at, event: notifyEvent{UnitActive: unit}}
	}
	ready := func(at time.Duration) timedNotify {
		return timedNotify{at: at, event: notifyEvent{Ready: true}}
	}
	shutdown := func(at time.Duration) timedNotify {
		return timedNotify{at: at, event: notifyEvent{Shutdown: "reboot"}}
	}
	unhealthy := errors.New("agent is unhealthy")
	for _, tc := range []struct {
		name      string
		earlier   []notifyEvent // reported before the cursor
		reports   []timedNotify
		rebooting bool
		exitAt    time.Duration
		cancelAt  time.Duration
		dialErr   error

		wantErr   []string // empty for success
		wantAfter time.Duration
		wantDials int
	}{
		{
			name:      "slow boot",
			reports:   []timedNotify{active(40*time.Second, "local-fs.target"), active(45*time.Second, agentReadyTarget)},
			wantAfter: 45 * time.Second,
			wantDials: 1,
		},
		{
			name:      "ready without agent",
			reports:   []timedNotify{active(2*time.Second, "basic.target"), ready(3 * time.Second)},
			wantErr:   []string{"READY=1", "after 3s", "basic.target"},
			wantAfter: 3 * time.Second,
		},
		{
			name:      "multi-user without agent",
			reports:   []timedNotify{active(3*time.Second, "multi-user.target")},
			wantErr:   []string{"PID 1 reported multi-user.target", "after 3s", "targets reached: none"},
			wantAfter: 3 * time.Second,
		},
		{
			name: "emergency",
			reports: []timedNotify{
				active(time.Second, "swap.target"), active(2*time.Second, "cryptsetup.target"),
				active(90*time.Second, "emergency.target"),
			},
			wantErr:   []string{"PID 1 reported emergency.target", "after 1m30s", "swap.target, cryptsetup.target"},
			wantAfter: 90 * time.Second,
		},
		{
			name:      "rescue",
			reports:   []timedNotify{active(4*time.Second, "rescue.target")},
			wantErr:   []string{"PID 1 reported rescue.target"},
			wantAfter: 4 * time.Second,
		},
		{
			name:      "shutdown",
			reports:   []timedNotify{shutdown(5 * time.Second)},
			wantErr:   []string{"X_SYSTEMD_SHUTDOWN=reboot"},
			wantAfter: 5 * time.Second,
		},
		{
			name:      "domain exit",
			reports:   []timedNotify{active(time.Second, "local-fs.target")},
			exitAt:    7 * time.Second,
			wantErr:   []string{"domain exited after 7s", "local-fs.target"},
			wantAfter: 7 * time.Second,
		},
		{
			name:      "no boot outcome",
			reports:   []timedNotify{active(time.Second, "swap.target"), active(4*time.Minute, "local-fs.target")},
			wantErr:   []string{"no boot outcome after 5m0s", agentReadyTarget, "last target: local-fs.target"},
			wantAfter: 5 * time.Minute,
		},
		{
			name:      "cancelled",
			cancelAt:  8 * time.Second,
			wantErr:   []string{"run abandoned"},
			wantAfter: 8 * time.Second,
		},
		{
			name:      "agent unreachable",
			reports:   []timedNotify{active(time.Second, agentReadyTarget)},
			dialErr:   unhealthy,
			wantErr:   []string{unhealthy.Error()},
			wantAfter: time.Second,
			wantDials: 1,
		},
		{
			name:      "earlier boot's reports",
			earlier:   []notifyEvent{{UnitActive: agentReadyTarget}, {Ready: true}},
			reports:   []timedNotify{active(6*time.Second, agentReadyTarget)},
			wantAfter: 6 * time.Second,
			wantDials: 1,
		},
		{
			name:      "reboot",
			rebooting: true,
			reports: []timedNotify{
				active(time.Second, agentReadyTarget), ready(2 * time.Second), shutdown(4 * time.Minute),
				active(8*time.Minute, agentReadyTarget),
			},
			wantAfter: 8 * time.Minute,
			wantDials: 1,
		},
		{
			name:      "reboot never starts",
			rebooting: true,
			reports:   []timedNotify{active(time.Second, agentReadyTarget)},
			wantErr:   []string{"no boot outcome after 5m0s", "previous boot's shutdown"},
			wantAfter: 5 * time.Minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder := &notifyRecorder{log: json.NewEncoder(io.Discard)}
				for _, event := range tc.earlier {
					recorder.record(event)
				}
				cursor := len(recorder.snapshot())
				done := make(chan struct{})
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				serial := filepath.Join(t.TempDir(), "serial.log")
				handle := &VMHandle{
					ctx:        ctx,
					notify:     recorder,
					done:       done,
					Plan:       VMPlan{SerialLog: serial},
					blockStats: &advancingBlockStats{},
				}

				started := time.Now()
				stop := make(chan struct{})
				reported := make(chan struct{})
				go func() {
					defer close(reported)
					for _, report := range tc.reports {
						select {
						case <-time.After(time.Until(started.Add(report.at))):
							recorder.record(report.event)
						case <-stop:
							return
						}
					}
				}()
				if tc.exitAt != 0 {
					time.AfterFunc(tc.exitAt, func() { close(done) })
				}
				if tc.cancelAt != 0 {
					time.AfterFunc(tc.cancelAt, func() { cancel(errors.New("run abandoned")) })
				}

				dials := 0
				var dialedAfter time.Duration
				err := handle.awaitAgent(ctx, cursor, tc.rebooting, func(context.Context) error {
					dials++
					dialedAfter = time.Since(started)
					return tc.dialErr
				})
				returned := time.Since(started)
				close(stop)
				<-reported

				if dials != tc.wantDials {
					t.Errorf("agent dialed %d times, want %d", dials, tc.wantDials)
				}
				evidence := bootEvidenceFiles(t, serial)
				if len(tc.wantErr) == 0 {
					if err != nil {
						t.Fatalf("awaitAgent() = %v", err)
					}
					if dialedAfter != tc.wantAfter {
						t.Errorf("agent dialed after %s, want %s", dialedAfter, tc.wantAfter)
					}
					if len(evidence) != 0 {
						t.Errorf("successful wait captured evidence %v", evidence)
					}
					return
				}
				if err == nil {
					t.Fatal("awaitAgent() succeeded")
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("awaitAgent() = %q, want it to mention %q", err, want)
					}
				}
				// A failure also spends the interval between its two block
				// samples.
				if want := tc.wantAfter + blockStatsInterval; returned != want {
					t.Errorf("awaitAgent() returned after %s, want %s", returned, want)
				}
				if len(evidence) != 1 {
					t.Fatalf("evidence files = %v, want one", evidence)
				}
				data, readErr := os.ReadFile(evidence[0])
				if readErr != nil {
					t.Fatal(readErr)
				}
				var captured bootEvidence
				if err := json.Unmarshal(data, &captured); err != nil {
					t.Fatalf("decode %s: %v", data, err)
				}
				if captured.Failure != err.Error() {
					t.Errorf("evidence failure = %q, want %q", captured.Failure, err)
				}
				if len(captured.BlockStats) != 2 || captured.BlockStats[0].Stats == captured.BlockStats[1].Stats {
					t.Errorf("block samples = %+v, want two readings of advancing counters", captured.BlockStats)
				}
			})
		})
	}
}

func TestStartVMRequiresNotifyListenerForAgent(t *testing.T) {
	result, config := vmFixture(t)
	config.VSock.Enabled = true
	config.VSock.GuestCID = 4096
	config.Agent.RequireHealth = true
	booted := false
	runner := VMRunner{
		Executor: vmExecFunc(func(context.Context, io.Writer) error {
			booted = true
			return nil
		}),
		notifyListen: func() (notifySocket, uint32, error) { return nil, 0, os.ErrPermission },
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}

	result = runner.Run(context.Background(), result, config)

	if result.Status != StatusFailed || booted {
		t.Fatalf("Status = %q, booted = %t, want the start refused", result.Status, booted)
	}
	for _, want := range []string{"systemd notify listener", os.ErrPermission.Error()} {
		if !strings.Contains(result.FailureSummary, want) {
			t.Errorf("failure = %q, want it to mention %q", result.FailureSummary, want)
		}
	}
}

type advancingBlockStats struct{ reads uint64 }

func (s *advancingBlockStats) blockStats(context.Context) (blockStats, error) {
	s.reads++
	return blockStats{ReadReqs: s.reads}, nil
}

func bootEvidenceFiles(t *testing.T, serial string) []string {
	t.Helper()
	files, err := filepath.Glob(strings.TrimSuffix(serial, ".log") + "-boot-evidence-*.json")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// agentReadyNotify gives a runner a notify listener on which each guest's PID 1
// reports the agent target.
func agentReadyNotify(t *testing.T) func() (notifySocket, uint32, error) {
	return func() (notifySocket, uint32, error) {
		socket, address := listenUnixNotify(t)
		go func() { _ = sendNotify(address, "X_SYSTEMD_UNIT_ACTIVE="+agentReadyTarget) }()
		return socket, 4242, nil
	}
}
