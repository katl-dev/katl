package configapply

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func TestExecutorOutcomeHoldsWhenStatusWritesFail(t *testing.T) {
	errDisk := errors.New("no space left on device")
	const action = "sysctl-apply-vm.swappiness"

	// apply runs one live apply in which the status writes chosen by fails
	// return errDisk.
	apply := func(t *testing.T, failAction bool, rollbackErr error, fails func(write int) bool) (*confextHost, Outcome, error, int) {
		t.Helper()
		plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
		desired := sysctlConfiguration(map[string]string{"/etc/sysctl.d/95-demo.conf": "kernel.sysrq = 1\nvm.swappiness = 20\n"})
		host := planHostConfigurationChange(manifest.HostConfiguration{}, desired, sysctlHostRoot(t))
		runtime := &confextHost{rollbackErr: rollbackErr}
		if failAction {
			runtime.failName = action
		}
		runtime.sysctls = map[string]string{"kernel.sysrq": "16", "vm.swappiness": "60"}
		writes := 0
		executor := Executor{
			Runner: runtime, Activator: runtime, HostConfiguration: &host, Now: fixedNow, StatusPath: "status",
			statusWriter: func(string, generation.ConfigApplyStatus) error {
				writes++
				if fails(writes) {
					return errDisk
				}
				return nil
			},
		}
		_, outcome, err := executor.ExecuteLive(t.Context(), plan)
		return runtime, outcome, err, writes
	}

	for _, failAction := range []bool{false, true} {
		_, _, _, writes := apply(t, failAction, nil, func(int) bool { return false })
		for n := 1; n <= writes; n++ {
			for name, fails := range map[string]func(int) bool{
				"once":      func(write int) bool { return write == n },
				"from then": func(write int) bool { return write >= n },
			} {
				t.Run(fmt.Sprintf("action fails=%t write %d fails %s", failAction, n, name), func(t *testing.T) {
					runtime, outcome, err, _ := apply(t, failAction, nil, fails)

					if outcome == OutcomeApplied {
						t.Fatalf("outcome = applied with a lost status write, error = %v", err)
					}
					if runtime.active == candidateGeneration {
						t.Fatalf("candidate is still active; log = %v", runtime.log)
					}
					if want := map[string]string{"kernel.sysrq": "16", "vm.swappiness": "60"}; !maps.Equal(runtime.sysctls, want) {
						t.Fatalf("kernel values = %v, want %v", runtime.sysctls, want)
					}
					activated := slices.Contains(runtime.log, "activate "+candidateGeneration)
					if want := map[bool]Outcome{false: OutcomeRefusedBeforeActivation, true: OutcomeRolledBack}[activated]; outcome != want {
						t.Fatalf("outcome = %d, want %d; log = %v", outcome, want, runtime.log)
					}
					if slices.Contains(runtime.log, action) && failAction {
						if err == nil || !strings.Contains(err.Error(), "write refused") {
							t.Fatalf("error = %v, want the action error", err)
						}
					} else if !errors.Is(err, errDisk) {
						t.Fatalf("error = %v, want the write error", err)
					}
				})
			}
		}
	}

	t.Run("rollback failure", func(t *testing.T) {
		_, _, _, writes := apply(t, true, errors.New("previous confext is missing"), func(int) bool { return false })
		for n := 1; n <= writes; n++ {
			runtime, outcome, err, _ := apply(t, true, errors.New("previous confext is missing"), func(write int) bool { return write >= n })
			if !slices.Contains(runtime.log, "activate "+candidateGeneration) {
				continue
			}
			if outcome != OutcomeRollbackFailed || err == nil || !strings.Contains(err.Error(), "previous confext is missing") {
				t.Fatalf("write %d: outcome = %d, error = %v; want a reported rollback failure", n, outcome, err)
			}
		}
	})
}
