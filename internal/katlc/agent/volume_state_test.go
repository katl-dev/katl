package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

const volumeChangeCandidate = "generation-volume-change"

const startKeep = "systemctl start var-mnt-keep.mount"

// removeKeep and replaceKeep are volume changes to a node that mounts keep.
const (
	removeKeep  = "    volumes: []\n"
	replaceKeep = `    volumes:
      - name: keep
        selector:
          partition:
            partUUID: spare-part
        filesystem: xfs
        wipe: true
`
)

// volumeChange is an accepted live apply on a node that runs generation-0,
// which mounts volume keep from vdb1.
type volumeChange struct {
	server   *testServer
	executor *Executor
	accepted operation.OperationRecord
	storage  *storageRunner
}

func newVolumeChange(t *testing.T, volumes string) *volumeChange {
	t.Helper()
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	mountKeep(t, server.Root)
	storage := &storageRunner{keepMounted: true}
	server.RunVolumeDiscovery = storage.run
	server.volumeDevices = hermeticVolumeDevices(t)

	change := &volumeChange{server: server, storage: storage}
	server.Dispatcher = dispatchFunc(func(_ context.Context, record operation.OperationRecord) error {
		change.accepted = record
		return nil
	})
	if _, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "volume-change",
		Actor: "test", CandidateGenerationId: volumeChangeCandidate, VolumeRebinds: []string{"node-a/keep"},
		ConfigYaml: "apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\nmetadata:\n  sourceID: operator\n  desiredVersion: \"4\"\napply:\n  mode: auto\nspec:\n  clusterDefaults:\n" + volumes,
	}); err != nil {
		t.Fatal(err)
	}

	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.RunTool = storage.run
	executor.volumeDevices = server.volumeDevices
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	change.executor = executor
	return change
}

// mountKeep gives generation-0 volume keep.
func mountKeep(t *testing.T, root string) {
	t.Helper()
	spec, status, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.VolumeBindings = []generation.VolumeBinding{keepBinding}
	digest, err := generation.CanonicalSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	status.SpecDigest = digest
	for _, name := range []string{"spec.json", "status.json"} {
		if err := os.Remove(filepath.Join(root, "var/lib/katl/generations/generation-0", name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	var current manifest.Manifest
	if err := json.Unmarshal([]byte(configApplyInstallManifestJSON), &current); err != nil {
		t.Fatal(err)
	}
	current.Install.Volumes = []manifest.Volume{keepVolume}
	if err := configapply.WriteGenerationManifest(root, "generation-0", current); err != nil {
		t.Fatal(err)
	}
}

func (c *volumeChange) record(t *testing.T) operation.OperationRecord {
	t.Helper()
	record, err := c.server.Store.Read(c.accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

type failingActivator struct{ fakeConfigApplyActivator }

func (a *failingActivator) Activate(context.Context, generation.Record) error {
	return errors.New("activation failed")
}

// unmountableRunner fails every volume mount activation, so the rollback fails
// as the forward apply did.
type unmountableRunner struct{}

func (unmountableRunner) Run(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	if command.Name == "volume-mount-activate" {
		return configapply.CommandResult{ExitStatus: 1}, nil
	}
	return (&fakeConfigApplyRunner{}).Run(ctx, command)
}

func TestFailedVolumeChangeMountsOrNamesStoppedVolume(t *testing.T) {
	for _, test := range []struct {
		name    string
		volumes string
		break_  func(t *testing.T, c *volumeChange)
		// mounted reports that keep's old storage is intact and is mounted again.
		mounted bool
		result  string
		says    []string
		// pending reports that the failed apply leaves its candidate pending.
		pending bool
	}{
		{
			name: "removed volume, activation fails", volumes: removeKeep,
			break_:  func(_ *testing.T, c *volumeChange) { c.executor.ConfigApplyActivator = &failingActivator{} },
			mounted: true, result: operation.ResultFailedRolledBack,
		},
		{
			name: "replaced volume, activation fails", volumes: replaceKeep,
			break_:  func(_ *testing.T, c *volumeChange) { c.executor.ConfigApplyActivator = &failingActivator{} },
			mounted: true, result: operation.ResultFailedRolledBack,
			says: []string{"storage selected for volumes keep was repartitioned or formatted"},
		},
		{
			name: "generation cannot be written", volumes: removeKeep,
			break_: func(t *testing.T, c *volumeChange) {
				path := filepath.Join(c.server.Root, "var/lib/katl/generations", volumeChangeCandidate)
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			mounted: true, result: operation.ResultFailedNeedsRepair,
			says: []string{"volumes keep were stopped for this apply and have been mounted again"},
		},
		{
			name: "rollback fails", volumes: removeKeep,
			break_: func(_ *testing.T, c *volumeChange) {
				c.executor.ConfigApplyRunner = unmountableRunner{}
			},
			result: operation.ResultFailedNeedsRepair, pending: true,
			says: []string{"volumes keep", "may not be mounted", "reboot"},
		},
		{
			name: "volume cannot be mounted again", volumes: removeKeep,
			break_: func(_ *testing.T, c *volumeChange) {
				c.executor.ConfigApplyActivator = &failingActivator{}
				c.storage.fail = func(argv []string) bool { return strings.Join(argv, " ") == startKeep }
			},
			result: operation.ResultFailedNeedsRepair,
			says:   []string{"volumes keep", "systemctl start var-mnt-keep.mount"},
		},
		{
			name: "boot default cannot be committed", volumes: removeKeep,
			break_: func(_ *testing.T, c *volumeChange) { c.server.efi.defaultErr = errors.New("boot default unavailable") },
			result: operation.ResultFailedNeedsRepair,
			says:   []string{"volumes keep", "may not be mounted", "reboot"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			change := newVolumeChange(t, test.volumes)
			test.break_(t, change)

			if err := change.executor.Execute(context.Background(), change.accepted); err == nil {
				t.Fatal("Execute() error = nil, want failure")
			}

			record := change.record(t)
			if test.mounted && !slices.Contains(change.storage.commands, startKeep) {
				t.Fatalf("commands = %q, want keep mounted again", change.storage.commands)
			}
			if record.Result != test.result {
				t.Fatalf("result = %q, want %q; record = %+v", record.Result, test.result, record)
			}
			if !test.mounted && strings.Contains(record.NextAction, "runtime state were restored") {
				t.Fatalf("next action = %q, want no claim that the runtime state was restored", record.NextAction)
			}
			if guidance := record.FailureReason + "\n" + record.NextAction; !mentionsAll(guidance, test.says...) {
				t.Fatalf("guidance = %q, want it to mention %q", guidance, test.says)
			}

			// Retrying is accepted once the advised removal is done.
			mover := change.server.BootMover
			err := mover.ValidateMutationBase("generation-0")
			if pending := err != nil && strings.Contains(err.Error(), "is pending"); pending != test.pending {
				t.Fatalf("ValidateMutationBase() error = %v, want pending candidate %t", err, test.pending)
			}
			if test.pending {
				remove := "katlctl node generations remove " + volumeChangeCandidate
				if !strings.Contains(record.NextAction, remove) || !strings.Contains(err.Error(), remove) {
					t.Fatalf("next action = %q, refusal = %v, want both to name %q", record.NextAction, err, remove)
				}
				if err := mover.Remove(volumeChangeCandidate); err != nil {
					t.Fatalf("Remove(%s) error = %v", volumeChangeCandidate, err)
				}
				if err := mover.ValidateMutationBase("generation-0"); err != nil {
					t.Fatalf("ValidateMutationBase() after removal error = %v", err)
				}
			}
		})
	}
}

// An agent that stops while it prepares a replacement leaves no executor, so
// only what was recorded before each step can name the volumes.
func TestInterruptedVolumeChangeNamesVolumes(t *testing.T) {
	change := newVolumeChange(t, replaceKeep)
	change.executor.RunTool = func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		if argv[0] == "mkfs.xfs" {
			runtime.Goexit()
		}
		return change.storage.run(ctx, argv, progress)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = change.executor.Execute(context.Background(), change.accepted)
	}()
	<-done

	if _, err := AuditStartup(change.server.Store, change.server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(change.server.BootMover, change.server.Store, change.server.Now(), nil); err != nil {
		t.Fatal(err)
	}

	record := change.record(t)
	if !record.Terminal || !mentionsAll(record.FailureReason+"\n"+record.NextAction, "volumes keep", "may not be mounted", "repartitioned or formatted", "katlctl cluster apply") {
		t.Fatalf("record = %+v, want terminal record naming keep as unmounted and rewritten", record)
	}
}

// mountedKeep models what is mounted at /var/mnt/keep: starting a mount unit
// that is already active mounts nothing.
type mountedKeep struct {
	source string
}

func (m *mountedKeep) mount(source string) {
	if m.source == "" {
		m.source = source
	}
}

// lateFailureRunner mounts the replacement in the forward volume activation and
// then fails it; the rollback's activation succeeds.
type lateFailureRunner struct {
	keep        *mountedKeep
	activations int
}

func (r *lateFailureRunner) Run(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	if command.Name == "volume-mount-activate" {
		r.activations++
		if r.activations == 1 {
			r.keep.mount("replacement")
			return configapply.CommandResult{ExitStatus: 1}, nil
		}
		r.keep.mount("previous")
	}
	return (&fakeConfigApplyRunner{}).Run(ctx, command)
}

func TestRollbackAfterVolumeActivationMountsPreviousStorage(t *testing.T) {
	for _, test := range []struct {
		name   string
		busy   bool
		source string
		result string
		says   []string
	}{
		{name: "replacement unmounted", source: "previous", result: operation.ResultFailedRolledBack},
		{
			name: "replacement busy", busy: true, source: "replacement", result: operation.ResultFailedNeedsRepair,
			says: []string{"volume keep", "may be mounted from the storage the apply prepared", "reboot"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			change := newVolumeChange(t, replaceKeep)
			keep := &mountedKeep{source: "previous"}
			change.executor.ConfigApplyRunner = &lateFailureRunner{keep: keep}
			change.executor.RunTool = func(ctx context.Context, argv []string, progress func(int)) ToolResult {
				switch strings.Join(argv, " ") {
				case "systemctl stop var-mnt-keep.mount":
					if test.busy && keep.source == "replacement" {
						return ToolResult{ExitStatus: 1, Stderr: []byte("target is busy")}
					}
					keep.source = ""
				case startKeep:
					keep.mount("previous")
				}
				return change.storage.run(ctx, argv, progress)
			}

			if err := change.executor.Execute(context.Background(), change.accepted); err == nil {
				t.Fatal("Execute() error = nil, want failure")
			}

			record := change.record(t)
			if keep.source != test.source || record.Result != test.result {
				t.Fatalf("mounted = %q, result = %q, want %q and %q; record = %+v", keep.source, record.Result, test.source, test.result, record)
			}
			if guidance := record.FailureReason + "\n" + record.NextAction; !mentionsAll(guidance, test.says...) {
				t.Fatalf("guidance = %q, want it to mention %q", guidance, test.says)
			}
		})
	}
}

// An open mapping would be mounted in place of the volume's previous storage.
func TestRestoreClosesPreparedMappingBeforeMounting(t *testing.T) {
	for _, test := range []struct {
		name   string
		inUse  bool
		source string
	}{
		{name: "mapping closed", source: "previous"},
		{name: "mapping in use", inUse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mapping, mounted := "replacement", ""
			recovery := &volumeRecovery{
				stopped:  []string{"keep"},
				prepared: []disk.VolumePlan{{Name: "keep", Encrypted: true}},
				mapped:   []string{"keep"},
				run: func(_ context.Context, argv []string, _ func(int)) ToolResult {
					switch {
					case slices.Contains(argv, "detach"):
						if test.inUse {
							return ToolResult{ExitStatus: 1, Stderr: []byte("device in use")}
						}
						mapping = ""
					case strings.Join(argv, " ") == startKeep:
						if mapping == "" {
							mapping = "previous"
						}
						mounted = mapping
					}
					return ToolResult{}
				},
			}

			err := recovery.restore(context.Background(), errors.New("apply failed"))

			if mounted != test.source || test.inUse != (len(recovery.stopped) > 0) {
				t.Fatalf("mounted = %q, stopped = %q, error = %v", mounted, recovery.stopped, err)
			}
		})
	}
}
