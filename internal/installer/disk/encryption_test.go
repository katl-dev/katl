package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/recoverykey"
)

const testRecoveryKey = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"

// encryptionRunner records each command and what the recovery key file held
// while it ran.
type encryptionRunner struct {
	commands []string
	keyFiles []string
	dir      string
	// definitions is what repart was given.
	definitions string
}

func (r *encryptionRunner) Run(_ context.Context, name string, args ...string) error {
	command := name + " " + strings.Join(args, " ")
	r.commands = append(r.commands, command)
	held := ""
	if info, err := os.Stat(filepath.Join(r.dir, "state")); err == nil {
		data, err := os.ReadFile(filepath.Join(r.dir, "state"))
		if err != nil {
			return err
		}
		held = info.Mode().Perm().String() + " " + string(data)
	}
	r.keyFiles = append(r.keyFiles, held)
	for _, arg := range args {
		definitions, ok := strings.CutPrefix(arg, "--definitions=")
		if !ok || !strings.Contains(command, "systemd-repart") {
			continue
		}
		files, err := filepath.Glob(filepath.Join(definitions, "*.conf"))
		if err != nil {
			return err
		}
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			r.definitions += string(data)
		}
	}
	return nil
}

func encryptedPlan() DiskLayoutPlan {
	plan := executorPlan()
	plan.VolumeMounts = nil
	for i := range plan.Partitions {
		plan.Partitions[i].Encrypted = plan.Partitions[i].GPTLabel == GPTLabelState
	}
	return plan
}

func parsedKey(t *testing.T) recoverykey.Key {
	t.Helper()
	key, err := recoverykey.Parse(testRecoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestEncryptedStateWithoutKeyRunsNothing(t *testing.T) {
	runner := &encryptionRunner{dir: t.TempDir()}
	executor := DiskExecutor{Commands: runner, KeyDir: runner.dir}

	_, err := executor.ExecuteGroup(context.Background(), DiskExecutionRequest{Plan: encryptedPlan(), AllowDestructive: true}, PrepareOperations)

	if !errors.Is(err, ErrNoRecoveryKey) || len(runner.commands) != 0 {
		t.Fatalf("ExecuteGroup() = %v after %q, want ErrNoRecoveryKey and no command", err, runner.commands)
	}
}

func TestEncryptedStateIsProvedBeforeItIsMounted(t *testing.T) {
	runner := &encryptionRunner{dir: t.TempDir()}
	executor := DiskExecutor{Commands: runner, KeyDir: runner.dir}
	request := DiskExecutionRequest{Plan: encryptedPlan(), AllowDestructive: true, TargetMountPrefix: "/mnt/target", Keys: map[string]recoverykey.Key{"state": parsedKey(t)}}

	for _, group := range []DiskOperationGroup{PartitionOperations, MountOperations} {
		if _, err := executor.ExecuteGroup(context.Background(), request, group); err != nil {
			t.Fatalf("ExecuteGroup(%s) error = %v", group, err)
		}
	}

	keyFile := filepath.Join(runner.dir, "state")
	device := "/dev/disk/by-partuuid/uuid-katl_state"
	order := []string{
		"systemd-repart --offline=no --tpm2-device=auto --tpm2-pcrs= --dry-run=no",
		"systemd-cryptsetup attach katl-state " + device + " " + keyFile + " luks,headless=true,tries=1",
		"systemd-cryptsetup detach katl-state",
		"systemd-cryptsetup attach katl-state " + device + " - luks,headless=true,tries=1,tpm2-device=auto",
		"mount /dev/mapper/katl-state /mnt/target/var",
	}
	position := -1
	for _, want := range order {
		i := slices.IndexFunc(runner.commands, func(command string) bool { return strings.Contains(command, want) })
		if i <= position {
			t.Fatalf("command %q at %d, want after %d; commands:\n%s", want, i, position, strings.Join(runner.commands, "\n"))
		}
		position = i
	}
	for i, command := range runner.commands {
		reads := strings.Contains(command, order[0]) || strings.HasPrefix(command, order[1])
		want := ""
		if reads {
			want = "-rw------- " + testRecoveryKey
		}
		if runner.keyFiles[i] != want {
			t.Errorf("key file during %q = %q, want %q", command, runner.keyFiles[i], want)
		}
	}
	if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("key file remains after the install: %v", err)
	}
	for _, want := range []string{"Encrypt=key-file+tpm2\n", "KeyFile=" + keyFile + "\n", "EncryptKDF=minimal\n", "Discard=yes\n"} {
		if strings.Count(runner.definitions, want) != 1 {
			t.Errorf("repart definitions lack exactly one %q:\n%s", want, runner.definitions)
		}
	}
}

func TestKeyFileRefusesMissingKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")

	err := writeKeyFile(path, recoverykey.Key{})

	if _, statErr := os.Stat(path); err == nil || !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("writeKeyFile(zero Key) = %v, file: %v; want a refusal and no file", err, statErr)
	}
}

// tpmRunner stands in for systemd-creds. unseal is what decrypting writes, or
// the sealed input when empty.
type tpmRunner struct {
	fail   string
	unseal string
}

func (r tpmRunner) Run(_ context.Context, _ string, args ...string) error {
	verb, in, out := args[len(args)-3], args[len(args)-2], args[len(args)-1]
	if verb == r.fail {
		return errors.New("TPM2 support is not available")
	}
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	if verb == "decrypt" && r.unseal != "" {
		data = []byte(r.unseal)
	}
	return os.WriteFile(out, data, 0o600)
}

func TestCheckEncryption(t *testing.T) {
	plaintext := executorPlan()
	for _, test := range []struct {
		name   string
		plan   DiskLayoutPlan
		key    recoverykey.Key
		runner tpmRunner
		want   error
	}{
		{name: "plaintext needs neither", plan: plaintext, runner: tpmRunner{fail: "encrypt"}},
		{name: "key and TPM", plan: encryptedPlan(), key: parsedKey(t)},
		{name: "no key", plan: encryptedPlan(), want: ErrNoRecoveryKey},
		{name: "TPM cannot seal", plan: encryptedPlan(), key: parsedKey(t), runner: tpmRunner{fail: "encrypt"}, want: ErrNoTPM},
		{name: "TPM cannot unseal", plan: encryptedPlan(), key: parsedKey(t), runner: tpmRunner{fail: "decrypt"}, want: ErrNoTPM},
		{name: "TPM unseals another value", plan: encryptedPlan(), key: parsedKey(t), runner: tpmRunner{unseal: "other"}, want: ErrNoTPM},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := DiskExecutor{Commands: test.runner, KeyDir: t.TempDir()}

			err := executor.CheckEncryption(context.Background(), test.plan, map[string]recoverykey.Key{"state": test.key})

			if !errors.Is(err, test.want) {
				t.Fatalf("CheckEncryption() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestValidateAppliedEncryptedState(t *testing.T) {
	opened := func(mapping string) []BlockDevice {
		return []BlockDevice{{Type: discovery.DeviceCrypt, Path: mapping, FilesystemSignature: "ext4"}}
	}
	for _, test := range []struct {
		name      string
		signature string
		children  []BlockDevice
		source    string
		want      string
	}{
		{name: "mounted from the state mapping", signature: discovery.SignatureLUKS, children: opened(StateMappingPath), source: StateMappingPath},
		{name: "written in plaintext", signature: "ext4", source: "/dev/vdb4", want: "encryption was requested"},
		{name: "another mapping", signature: discovery.SignatureLUKS, children: opened("/dev/mapper/other"), source: "/dev/mapper/other", want: "is not open as " + StateMappingPath},
		{name: "mounted around the mapping", signature: discovery.SignatureLUKS, children: opened(StateMappingPath), source: "/dev/vdb4", want: "not the target disk partition " + StateMappingPath},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := twoKatlDisks()
			state := &facts.BlockDevices[1].Partitions[3]
			state.FilesystemSignature, state.Partitions = test.signature, test.children
			if test.signature == discovery.SignatureLUKS {
				state.FilesystemVersion = "2"
			}
			plan := boundTestPlan(facts)
			plan.Partitions = []PartitionPlan{{Name: "state", GPTLabel: GPTLabelState, MountPath: "/var", Encrypted: true}}
			plan.Boot.RootPartitionLabel = GPTLabelRootA
			facts.Mounts = []MountFact{{Source: test.source, Target: "/mnt/target/var"}}

			err := ValidateAppliedLayoutAt(facts, plan, "/mnt/target")

			if test.want == "" {
				if err != nil {
					t.Fatalf("ValidateAppliedLayoutAt() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateAppliedLayoutAt() error = %v, want %q", err, test.want)
			}
		})
	}
}

// The rows of the ADR-023 table for a volume with wipe false. That the TPM
// opens a LUKS2 volume and what filesystem it holds are proved by unlocking it.
func TestKeepingAVolumeRequiresItToMatchTheRequest(t *testing.T) {
	luks := func(version string) BlockDevice {
		return BlockDevice{Path: "/dev/vdb1", FilesystemSignature: discovery.SignatureLUKS, FilesystemVersion: version}
	}
	plain := BlockDevice{Path: "/dev/vdb1", FilesystemSignature: "xfs"}
	empty := BlockDevice{Path: "/dev/vdb1"}
	other := BlockDevice{Path: "/dev/vdb1", FilesystemSignature: "LVM2_member"}
	for _, test := range []struct {
		name      string
		encrypted bool
		partition BlockDevice
		want      string
	}{
		{name: "LUKS2 kept encrypted", encrypted: true, partition: luks("2")},
		{name: "plaintext kept plaintext", partition: plain},
		{name: "plaintext asked to be encrypted", encrypted: true, partition: plain, want: "unencrypted xfs filesystem, but encryption was requested"},
		{name: "LUKS2 asked to be plaintext", partition: luks("2"), want: "request encryption to keep its data"},
		{name: "LUKS1 asked to be encrypted", encrypted: true, partition: luks("1"), want: "cannot reuse"},
		{name: "LUKS1 asked to be plaintext", partition: luks("1"), want: "cannot reuse"},
		{name: "another signature", encrypted: true, partition: other, want: "cannot reuse"},
		{name: "empty asked to be encrypted", encrypted: true, partition: empty, want: "no reusable filesystem"},
		{name: "empty asked to be plaintext", partition: empty, want: "no reusable filesystem"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateReusableVolume(VolumePlan{Name: "data", Filesystem: "xfs", Encrypted: test.encrypted}, test.partition)

			if test.want == "" {
				if err != nil {
					t.Fatalf("validateReusableVolume() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "set wipe to true") {
				t.Fatalf("validateReusableVolume() error = %v, want %q and the wipe that resolves it", err, test.want)
			}
		})
	}
}

func TestVolumeMappingOpenElsewhereIsRefused(t *testing.T) {
	open := []BlockDevice{{Path: VolumeMappingPath("data"), Type: discovery.DeviceCrypt}}
	own := BlockDevice{Path: "/dev/vdb1", Type: "part"}
	for _, test := range []struct {
		name    string
		devices []BlockDevice
		refused bool
	}{
		{name: "not open", devices: []BlockDevice{{Path: "/dev/vdb", Partitions: []BlockDevice{own}}}},
		{name: "open on the volume's partition", devices: []BlockDevice{{Path: "/dev/vdb", Partitions: []BlockDevice{{Path: own.Path, Partitions: open}}}}},
		{name: "open on another partition", devices: []BlockDevice{{Path: "/dev/vdc", Partitions: []BlockDevice{{Path: "/dev/vdc1", Partitions: open}}}}, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := CheckVolumeMapping(HardwareFacts{BlockDevices: test.devices}, own, "data")

			if (err != nil) != test.refused {
				t.Fatalf("CheckVolumeMapping() error = %v, refused want %v", err, test.refused)
			}
		})
	}
}

func TestProvePreservedAcceptsAnOpenVolumeOnlyAsKatlHoldsIt(t *testing.T) {
	for _, test := range []struct {
		name        string
		mountpoints []string
		filesystem  string
		refused     string
	}{
		{name: "mounted as the volume", mountpoints: []string{VolumeMountRoot + "/data"}, filesystem: "xfs"},
		{name: "not mounted", filesystem: "xfs"},
		{name: "mounted elsewhere too", mountpoints: []string{VolumeMountRoot + "/data", "/mnt/copy"}, filesystem: "xfs", refused: "/dev/vdb1"},
		{name: "holding another filesystem", mountpoints: []string{VolumeMountRoot + "/data"}, filesystem: "ext4", refused: "ext4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			partition := dataPartition()
			partition.FilesystemSignature, partition.FilesystemVersion = discovery.SignatureLUKS, "2"
			partition.Partitions = []BlockDevice{{Path: VolumeMappingPath("data"), Type: discovery.DeviceCrypt, FilesystemSignature: test.filesystem, Mountpoints: test.mountpoints}}
			plan := formatVolume()
			plan.Wipe, plan.Encrypted = false, true
			source := discovery.StaticDiscoverySource{Facts: HardwareFacts{BlockDevices: []BlockDevice{volumeDiskWith(partition)}}}
			commands := &NoopCommandRunner{}

			err := (DiskExecutor{Commands: commands, Discovery: source}).ProvePreserved(context.Background(), []VolumePlan{plan})

			if test.refused == "" && err != nil {
				t.Fatalf("ProvePreserved() error = %v, want the open volume kept", err)
			}
			if test.refused != "" && (!errors.Is(err, ErrVolumeRefused) || !mentions(err, test.refused)) {
				t.Fatalf("ProvePreserved() error = %v, want ErrVolumeRefused naming %q", err, test.refused)
			}
			if got := countCalls(commands.Calls, "systemd-cryptsetup"); got != 0 {
				t.Fatalf("systemd-cryptsetup ran %d times on an open volume", got)
			}
		})
	}
}

func TestWithoutVolumeUseOnlyClearsSelectedVolume(t *testing.T) {
	facts := HardwareFacts{
		BlockDevices: []BlockDevice{{
			Path: "/dev/vdb", Type: discovery.DeviceDisk, Partitions: []BlockDevice{
				{Path: "/dev/vdb1", Type: discovery.DevicePartition, Mountpoints: []string{"/var/mnt/data"}},
				{Path: "/dev/vdb2", Type: discovery.DevicePartition, Mountpoints: []string{"/var/mnt/other"}},
			},
		}},
		Mounts: []discovery.MountFact{
			{Source: "/dev/vdb1", Target: "/var/mnt/data"},
			{Source: "/dev/vdb2", Target: "/var/mnt/other"},
		},
	}

	filtered := WithoutVolumeUse(facts, []string{"data"})

	if len(filtered.Mounts) != 1 || filtered.Mounts[0].Target != "/var/mnt/other" {
		t.Fatalf("filtered mounts = %#v", filtered.Mounts)
	}
	partitions := filtered.BlockDevices[0].Partitions
	if len(partitions[0].Mountpoints) != 0 || len(partitions[1].Mountpoints) != 1 {
		t.Fatalf("filtered partitions = %#v", partitions)
	}
	if len(facts.Mounts) != 2 || len(facts.BlockDevices[0].Partitions[0].Mountpoints) != 1 {
		t.Fatal("WithoutVolumeUse mutated its input")
	}
}
