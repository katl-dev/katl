package scenarios

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWaitUnitActiveOutlastsActivating(t *testing.T) {
	states := []string{"activating", "activating", "active"}
	calls := 0
	err := waitUnitActive(context.Background(), "kubelet.service", func(context.Context) (string, error) {
		state := states[min(calls, len(states)-1)]
		calls++
		return state, nil
	})
	if err != nil || calls != len(states) {
		t.Fatalf("waitUnitActive = %v after %d probes, want success after %d", err, calls, len(states))
	}
}

func TestWaitUnitActiveReportsLastStateOnDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	err := waitUnitActive(ctx, "kubelet.service", func(context.Context) (string, error) { return "activating", nil })
	if err == nil || !strings.Contains(err.Error(), `kubelet.service is "activating"`) {
		t.Fatalf("waitUnitActive = %v, want an error naming the last state activating", err)
	}
}

func TestWaitUnitActiveStopsOnProbeError(t *testing.T) {
	calls := 0
	err := waitUnitActive(context.Background(), "kubelet.service", func(context.Context) (string, error) {
		calls++
		return "", errors.New("agent unreachable")
	})
	if err == nil || calls != 1 {
		t.Fatalf("waitUnitActive = %v after %d probes, want an immediate error", err, calls)
	}
}
