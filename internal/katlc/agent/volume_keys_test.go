package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/katl-dev/katl/internal/systemdisk"
)

const (
	replacedRecoveryKey = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"
	stagedRecoveryKey   = "vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc-vutrnlkj-ihgfedbc"
)

var encryption = &manifest.Encryption{Type: manifest.EncryptionLUKS2, Unlock: &manifest.Unlock{TPM2: &manifest.TPM2Unlock{}}}

// encryptingHost stands in for the tools of a node with an empty data disk
// vdb and a TPM. It records what each key file held when systemd-repart read
// it.
type encryptingHost struct {
	t        *testing.T
	commands []string
	keyFiles map[string]string
	prepared bool
}

func (h *encryptingHost) run(_ context.Context, argv []string, _ func(int)) ToolResult {
	switch argv[0] {
	case "lsblk":
		children := ""
		if h.prepared {
			children = `,"children":[{"name":"vdb1","path":"/dev/vdb1","type":"part","size":68702699520,"ro":false,"fstype":"crypto_LUKS","fsver":"2","uuid":"luks-data","partuuid":"part-data","partlabel":"u-data","mountpoints":[]}]`
		}
		return ToolResult{Stdout: []byte(`{"blockdevices":[` +
			`{"name":"vda","path":"/dev/vda","type":"disk","serial":"root","size":68719476736,"ro":false,"mountpoints":[],"children":[{"name":"vda5","path":"/dev/vda5","type":"part","size":1073741824,"ro":false,"partlabel":"KATL_STATE","mountpoints":["/var"]}]},` +
			`{"name":"vdb","path":"/dev/vdb","type":"disk","serial":"data","size":68719476736,"ro":false,"pttype":"gpt","mountpoints":[]` + children + `}` +
			`]}`)}
	case "findmnt":
		return ToolResult{Stdout: []byte(`{"filesystems":[]}`)}
	case "ip":
		return ToolResult{Stdout: []byte(`[]`)}
	}
	h.commands = append(h.commands, strings.Join(argv, " "))
	switch argv[0] {
	case "systemd-creds":
		data, err := os.ReadFile(argv[len(argv)-2])
		if err == nil {
			err = os.WriteFile(argv[len(argv)-1], data, 0o600)
		}
		if err != nil {
			h.t.Errorf("systemd-creds: %v", err)
		}
	case "systemd-repart":
		h.prepared = true
		for _, arg := range argv {
			dir, ok := strings.CutPrefix(arg, "--definitions=")
			if !ok {
				continue
			}
			definitions, _ := filepath.Glob(filepath.Join(dir, "*.conf"))
			for _, definition := range definitions {
				data, err := os.ReadFile(definition)
				if err != nil {
					h.t.Errorf("read definition: %v", err)
				}
				for line := range strings.Lines(string(data)) {
					if path, ok := strings.CutPrefix(strings.TrimSpace(line), "KeyFile="); ok {
						key, err := os.ReadFile(path)
						if err != nil {
							h.t.Errorf("read key file: %v", err)
						}
						h.keyFiles[path] = string(key)
					}
				}
			}
		}
	}
	return ToolResult{}
}

func encryptedVolumeYAML() string {
	return strings.Join([]string{
		"apiVersion: katl.dev/v1alpha1",
		"kind: NodeConfigurationChange",
		"metadata:",
		"  sourceID: operator",
		"  desiredVersion: \"4\"",
		"apply:",
		"  mode: live",
		"spec:",
		"  clusterDefaults:",
		"    volumes:",
		"      - name: data",
		"        selector:",
		"          disk:",
		"            serial: data",
		"        filesystem: xfs",
		"        wipe: true",
		"        encryption:",
		"          type: luks2",
		"          unlock:",
		"            tpm2: {}",
		"",
	}, "\n")
}

func TestApplyCreatesEncryptedVolumeOnlyWithItsStagedKey(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	host := &encryptingHost{t: t, keyFiles: map[string]string{}}
	server.RunVolumeDiscovery = host.run
	server.volumeDevices = hermeticVolumeDevices(t)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.RunTool = host.run
	executor.volumeDevices = server.volumeDevices
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	executor.BootMover = server.BootMover
	executor.recoveryKeys = server.recoveryKeys
	executor.MountBootRoot = func(context.Context, string) error { return nil }
	server.Dispatcher = executor
	ctx := context.Background()
	request := func(reference string) *agentapi.GenerationApplyRequest {
		return &agentapi.GenerationApplyRequest{
			ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "req-encrypted-" + reference,
			Actor: "test-actor", CandidateGenerationId: "generation-encrypted", ConfigYaml: encryptedVolumeYAML(),
			RecoveryKeysReference: reference,
		}
	}
	stage := func(key string) string {
		t.Helper()
		staged, err := server.StageRecoveryKeys(ctx, &agentapi.StageRecoveryKeysRequest{
			ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
			RecoveryKeys: map[string]string{"data": key},
		})
		if err != nil {
			t.Fatal(err)
		}
		return staged.Reference
	}

	validation, err := server.ValidateConfig(ctx, &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "req-encrypted", Actor: "test-actor",
		ApplyMode: generation.ApplyModeLive, CandidateGenerationId: "generation-encrypted", ConfigYaml: encryptedVolumeYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !validation.Accepted || !slices.Equal(validation.EncryptedVolumeCreations, []string{"data"}) {
		t.Fatalf("validation = %+v, want data listed as an encrypted creation", validation)
	}

	replaced := stage(replacedRecoveryKey)
	current := stage(stagedRecoveryKey)
	for name, reference := range map[string]string{"no reference": "", "replaced by a later request": replaced} {
		if _, err := server.ApplyGeneration(ctx, request(reference)); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("ApplyGeneration(%s) error = %v, want FailedPrecondition", name, err)
		}
	}
	if len(host.commands) != 0 {
		t.Fatalf("refused applies ran %q", host.commands)
	}

	accepted, err := server.ApplyGeneration(ctx, request(current))
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Result != operation.ResultSucceeded {
		t.Fatalf("record = %+v, want success", record)
	}
	reported, err := server.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: accepted.OperationId})
	if err != nil {
		t.Fatal(err)
	}
	if got := reported.GetEncryptedVolumes(); len(got) != 1 || got[0].Name != "data" || got[0].LuksUuid != "luks-data" {
		t.Errorf("reported encrypted volumes = %v, want data with its LUKS UUID", got)
	}
	// systemd-cryptsetup reports success for a name that is already open on
	// something else, so the name is closed before it is first opened.
	first := slices.IndexFunc(host.commands, func(command string) bool { return strings.HasPrefix(command, "systemd-cryptsetup ") })
	if first < 0 || host.commands[first] != "systemd-cryptsetup detach katl-volume-data" {
		t.Errorf("the new volume's mapping was not closed before it was opened: %q", host.commands)
	}
	keyFile := filepath.Join(server.Root, "run/katl/recovery-keys", accepted.OperationId, "data")
	if want := map[string]string{keyFile: stagedRecoveryKey}; len(host.keyFiles) != 1 || host.keyFiles[keyFile] != want[keyFile] {
		t.Errorf("systemd-repart read key files %v, want %v", host.keyFiles, want)
	}
	for _, command := range host.commands {
		if strings.Contains(command, stagedRecoveryKey) {
			t.Errorf("key is an argument of %q", command)
		}
	}
	if err := filepath.WalkDir(server.Root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), stagedRecoveryKey) || strings.Contains(string(data), replacedRecoveryKey) {
			t.Errorf("a recovery key remains in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func dataKey(t *testing.T) map[string]recoverykey.Key {
	t.Helper()
	key, err := recoverykey.Parse(stagedRecoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]recoverykey.Key{"data": key}
}

func TestClaimRecoveryKeys(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		volumes []string
		after   time.Duration
		refused bool
	}{
		{name: "staged volume", volumes: []string{"data"}, after: recoveryKeyStageTTL - time.Second},
		{name: "expired", volumes: []string{"data"}, after: recoveryKeyStageTTL, refused: true},
		{name: "a volume without a key", volumes: []string{"data", "logs"}, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			stage := &recoveryKeyStage{}
			reference, err := stage.stage(dataKey(t), now)
			if err != nil {
				t.Fatal(err)
			}

			err = stage.claim(reference, "operation-1", test.volumes, now.Add(test.after))

			if (err != nil) != test.refused {
				t.Fatalf("claim() error = %v, refused want %v", err, test.refused)
			}
			if test.refused {
				return
			}
			if err := stage.claim(reference, "operation-2", test.volumes, now); err == nil {
				t.Fatal("a second operation claimed the same keys")
			}
			stage.release("operation-1")
			if held := stage.operationKeys("operation-1"); len(held) != 0 {
				t.Fatalf("%d keys held after the operation ended", len(held))
			}
		})
	}
}

// lockedVolumeHost reports vdb1 as a LUKS2 partition. Its TPM works, and it
// opens no volume when locked is set.
type lockedVolumeHost struct {
	storageRunner
	noTPM  bool
	locked bool
}

func (h *lockedVolumeHost) run(ctx context.Context, argv []string, progress func(int)) ToolResult {
	if argv[0] == "lsblk" {
		result := h.storageRunner.run(ctx, argv, progress)
		result.Stdout = []byte(strings.Replace(string(result.Stdout), `"fstype":"xfs","uuid":"spare-fs"`, `"fstype":"crypto_LUKS","fsver":"2","uuid":"luks-data","partlabel":"u-data"`, 1))
		return result
	}
	result := h.storageRunner.run(ctx, argv, progress)
	switch {
	case argv[0] == "systemd-creds" && h.noTPM:
		return ToolResult{ExitStatus: 1, Stderr: []byte("no TPM2 device")}
	case argv[0] == "systemd-creds":
		data, err := os.ReadFile(argv[len(argv)-2])
		if err == nil {
			err = os.WriteFile(argv[len(argv)-1], data, 0o600)
		}
		if err != nil {
			return ToolResult{Err: err}
		}
	case argv[0] == "systemd-cryptsetup" && argv[1] == "attach" && h.locked:
		return ToolResult{ExitStatus: 1, Stderr: []byte("failed to unseal")}
	}
	return result
}

func TestApplyVolumesRefusesBeforeStoppingOrFormatting(t *testing.T) {
	removed := keepVolume
	bindings := []generation.VolumeBinding{keepBinding}
	encrypted := func(selector manifest.VolumeSelector, wipe bool) manifest.Volume {
		return manifest.Volume{Name: "data", Selector: selector, Filesystem: "xfs", Wipe: wipe, Encryption: encryption}
	}
	// spare holds one LUKS2 partition labelled as Katl's data volume.
	spare := manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "spare"}}

	for _, test := range []struct {
		name    string
		volume  manifest.Volume
		host    lockedVolumeHost
		keyless bool
		want    string
	}{
		{name: "no recovery key", volume: encrypted(spare, true), keyless: true, want: "no recovery key"},
		{name: "no usable TPM", volume: encrypted(spare, true), host: lockedVolumeHost{noTPM: true}, want: "TPM2"},
		{name: "a preserved volume the TPM does not open", volume: encrypted(spare, false), host: lockedVolumeHost{locked: true}, want: "enroll-tpm"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := test.host
			executor := &Executor{Root: t.TempDir(), RunTool: host.run, volumeDevices: hermeticVolumeDevices(t), recoveryKeys: &recoveryKeyStage{}}
			keys := executor.volumeKeys("operation-1")
			if !test.keyless {
				keys.keys = dataKey(t)
			}

			// The change also removes keep, whose mount must survive.
			_, err := executor.applyVolumes(context.Background(), &volumeRecovery{}, keys, volumesManifest(removed), volumesManifest(test.volume), bindings, "cp-1", nil, nil)

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("applyVolumes() error = %v, want %q", err, test.want)
			}
			for _, command := range host.commands {
				// Stopping the unlock unit of the mapping a proof has just
				// closed stops no volume.
				if command == "systemctl stop "+systemdisk.CryptsetupUnit(disk.VolumeMapping("data")) {
					continue
				}
				for _, forbidden := range []string{"systemctl stop", "wipefs", "mkfs", "systemd-repart"} {
					if strings.HasPrefix(command, forbidden) {
						t.Errorf("refusal ran %q", command)
					}
				}
			}
		})
	}
}

func TestRemovingAnEncryptedVolumeClosesItsMapping(t *testing.T) {
	// The unlock unit of a volume that was never mounted is not loaded, which
	// systemctl reports as a failed command with exit status 5.
	for name, unit := range map[string]ToolResult{
		"unlock unit loaded":     {},
		"unlock unit not loaded": {ExitStatus: 5, Err: errors.New("exit status 5")},
	} {
		t.Run(name, func(t *testing.T) {
			testRemovingAnEncryptedVolume(t, unit)
		})
	}
}

func testRemovingAnEncryptedVolume(t *testing.T, unit ToolResult) {
	t.Helper()
	host := &storageRunner{}
	run := func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		result := host.run(ctx, argv, progress)
		if argv[0] == "systemctl" && argv[1] == "stop" && strings.HasPrefix(argv[2], "systemd-cryptsetup@") {
			return unit
		}
		if argv[0] == "lsblk" {
			result.Stdout = []byte(strings.Replace(string(result.Stdout),
				`"fstype":"xfs","uuid":"spare-fs","partuuid":"spare-part","mountpoints":[]`,
				`"fstype":"crypto_LUKS","fsver":"2","uuid":"luks-data","partuuid":"spare-part","partlabel":"u-data","mountpoints":[],"children":[{"name":"katl-volume-data","path":"/dev/mapper/katl-volume-data","type":"crypt","size":1056964608,"ro":false,"fstype":"xfs","mountpoints":["/var/mnt/data"]}]`, 1))
		}
		return result
	}
	current := volumesManifest(manifest.Volume{
		Name: "data", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "spare"}}, Filesystem: "xfs", Encryption: encryption,
	})
	bindings := []generation.VolumeBinding{{Name: "data", PartitionUUID: "spare-part", FilesystemUUID: "luks-data"}}

	_, err := (&Executor{Root: t.TempDir(), RunTool: run, volumeDevices: hermeticVolumeDevices(t)}).applyVolumes(context.Background(), &volumeRecovery{}, volumeKeys{}, current, volumesManifest(), bindings, "cp-1", nil, nil)

	if err != nil {
		t.Fatalf("applyVolumes() error = %v", err)
	}
	want := []string{
		"systemctl stop var-mnt-data.mount",
		"systemd-cryptsetup detach katl-volume-data",
		`systemctl stop systemd-cryptsetup@katl\x2dvolume\x2ddata.service`,
	}
	if got := host.writes(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want the mount, then the mapping closed and its unlock unit: %q", got, want)
	}
}

// Stopping the unlock unit of a mapping in use would unmount what is on it.
func TestLockingABusyMappingStopsNothing(t *testing.T) {
	var commands []string
	busy := func(_ context.Context, argv []string, _ func(int)) ToolResult {
		commands = append(commands, strings.Join(argv, " "))
		return ToolResult{ExitStatus: 1, Stderr: []byte("Device or resource busy")}
	}

	err := lockVolumeMapping(context.Background(), busy, "katl-volume-data")

	if err == nil || !slices.Equal(commands, []string{"systemd-cryptsetup detach katl-volume-data"}) {
		t.Fatalf("lockVolumeMapping() = %v after %q, want only the failed detach", err, commands)
	}
}

// A change to a mounted encrypted volume's entry that keeps its data is applied
// without opening or writing the volume while it is in use.
func TestKeepingAMountedEncryptedVolume(t *testing.T) {
	host := &storageRunner{}
	// As on a node, opening the mapping starts its crypttab unit, and stopping
	// the unit closes the mapping.
	mounted, open, unit := true, true, true
	run := func(ctx context.Context, argv []string, progress func(int)) ToolResult {
		result := host.run(ctx, argv, progress)
		switch command := strings.Join(argv, " "); {
		case argv[0] == "systemd-creds":
			// A TPM that unseals what it sealed.
			data, err := os.ReadFile(argv[len(argv)-2])
			if err == nil {
				err = os.WriteFile(argv[len(argv)-1], data, 0o600)
			}
			if err != nil {
				t.Errorf("systemd-creds: %v", err)
			}
		case command == "systemctl stop var-mnt-data.mount":
			mounted = false
		case strings.HasPrefix(command, "systemctl stop systemd-cryptsetup@"):
			open, unit = false, false
		case strings.HasPrefix(command, "systemd-cryptsetup attach "):
			open, unit = true, true
		case strings.HasPrefix(command, "systemd-cryptsetup detach "):
			open = false
		case argv[0] == "lsblk":
			partition := `"fstype":"crypto_LUKS","fsver":"2","uuid":"luks-data","partuuid":"spare-part","partlabel":"u-data","mountpoints":[]`
			if open {
				mountpoints := `[]`
				if mounted {
					mountpoints = `["/var/mnt/data"]`
				}
				partition += `,"children":[{"name":"katl-volume-data","path":"/dev/mapper/katl-volume-data","type":"crypt","size":1056964608,"ro":false,"fstype":"xfs","mountpoints":` + mountpoints + `}]`
			}
			result.Stdout = []byte(strings.Replace(string(result.Stdout), `"fstype":"xfs","uuid":"spare-fs","partuuid":"spare-part","mountpoints":[]`, partition, 1))
		}
		return result
	}
	volume := manifest.Volume{
		Name: "data", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "spare"}}, Filesystem: "xfs", Encryption: encryption, Wipe: true,
	}
	kept := volume
	kept.Wipe = false
	bindings := []generation.VolumeBinding{{Name: "data", PartitionUUID: "spare-part", FilesystemUUID: "luks-data"}}

	got, err := (&Executor{Root: t.TempDir(), RunTool: run, volumeDevices: hermeticVolumeDevices(t)}).applyVolumes(context.Background(), &volumeRecovery{}, volumeKeys{dir: t.TempDir()}, volumesManifest(volume), volumesManifest(kept), bindings, "cp-1", nil, nil)

	if err != nil || !slices.Equal(got, bindings) {
		t.Fatalf("applyVolumes() = %v, %v, want the volume kept as %v", got, err, bindings)
	}
	// An active unit over a closed mapping never opens it again, so activation
	// would not mount the volume.
	if unit && !open {
		t.Fatalf("commands = %q, want the crypttab unit stopped with its mapping", host.commands)
	}
	stopped := slices.Index(host.commands, "systemctl stop var-mnt-data.mount")
	if stopped < 0 {
		t.Fatalf("commands = %q, want the mount stopped", host.commands)
	}
	for i, command := range host.commands {
		for _, forbidden := range []string{"wipefs", "mkfs", "systemd-repart"} {
			if strings.HasPrefix(command, forbidden) {
				t.Errorf("keeping the volume ran %q", command)
			}
		}
		if i < stopped && strings.HasPrefix(command, "systemd-cryptsetup attach ") {
			t.Errorf("opened the volume while it was in use: %q", command)
		}
	}
}
