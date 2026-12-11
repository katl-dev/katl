package vmtest

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestAwaitStateOutlastsFailuresAndMismatches(t *testing.T) {
	// A single-shot implementation fails on the first probe error; a
	// stop-on-error one never reaches the match.
	probes := []struct {
		value string
		err   error
	}{{"", errors.New("agent unreachable")}, {"activating", nil}, {"", errors.New("agent unreachable")}, {"active", nil}}
	calls := 0
	got, err := AwaitState(context.Background(), time.Minute, time.Millisecond, func(context.Context) (string, bool, error) {
		probe := probes[calls]
		calls++
		return probe.value, probe.value == "active", probe.err
	})
	if err != nil || got != "active" || calls != len(probes) {
		t.Fatalf("AwaitState = %q, %v after %d probes, want active after %d", got, err, calls, len(probes))
	}
}

func TestAwaitStateKeepsPollingUntilDeadline(t *testing.T) {
	// A sleep-only implementation that probes once after the delay would
	// make one call; polling must make several before the deadline.
	calls := 0
	got, err := AwaitState(context.Background(), 200*time.Millisecond, time.Millisecond, func(context.Context) (string, bool, error) {
		calls++
		return "activating", false, nil
	})
	if err == nil || got != "activating" || calls < 3 {
		t.Fatalf("AwaitState = %q, %v after %d probes, want the last state and an error after repeated probes", got, err, calls)
	}
}

func TestAwaitStateNamesLastObservationError(t *testing.T) {
	_, err := AwaitState(context.Background(), 100*time.Millisecond, time.Millisecond, func(context.Context) (string, bool, error) {
		return "", false, errors.New("dial refused")
	})
	if err == nil || !strings.Contains(err.Error(), "dial refused") {
		t.Fatalf("AwaitState error = %v, want it to name the last probe error", err)
	}
}

func TestAwaitStateHonorsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := AwaitState(ctx, time.Minute, time.Millisecond, func(context.Context) (string, bool, error) { return "", true, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("AwaitState = %v, want cancellation", err)
	}
}

func TestWaitManagementEndpointOutlastsRefusedDials(t *testing.T) {
	// A single-shot dial fails the node that is still bringing its agent up.
	endpoint := netip.MustParseAddrPort("192.0.2.1:9443")
	dials := 0
	err := waitManagementEndpoint(context.Background(), "cp-1", endpoint, time.Minute, func(context.Context, string, string) (net.Conn, error) {
		dials++
		if dials < 3 {
			return nil, errors.New("connection refused")
		}
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	})
	if err != nil || dials != 3 {
		t.Fatalf("waitManagementEndpoint = %v after %d dials, want success on the third", err, dials)
	}
}

func TestWaitManagementEndpointNamesLastDialError(t *testing.T) {
	endpoint := netip.MustParseAddrPort("192.0.2.1:9443")
	err := waitManagementEndpoint(context.Background(), "cp-1", endpoint, 100*time.Millisecond, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	})
	if err == nil || !strings.Contains(err.Error(), "connection refused") || !strings.Contains(err.Error(), "cp-1") {
		t.Fatalf("waitManagementEndpoint = %v, want an error naming the node and the last dial error", err)
	}
}
