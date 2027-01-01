package persistedrecord_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"golang.org/x/sys/unix"
)

const (
	moverRunning   = "gen0"
	moverCandidate = "gen1"
	bootState      = "var/lib/katl/boot"
)

var moverTime = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// foreignState is what kubeadm and kubelet leave on the state partition
// without syncing it: a written file no list would name, a rename and a
// removal.
var foreignState = struct {
	written, renamedFrom, renamed, removed string
	content                                []byte
}{
	written:     "var/lib/kubelet/config.yaml",
	renamedFrom: "var/lib/kubelet/pki/kubelet-client-2026.pem",
	renamed:     "var/lib/kubelet/pki/kubelet-client-current.pem",
	removed:     "var/lib/katl/kubernetes/etc-kubernetes/bootstrap-kubelet.conf",
	content:     []byte("kind: KubeletConfiguration\n"),
}

type moverFixture struct {
	root  string
	mover *generation.BootMover
}

func writeMoverGeneration(t *testing.T, root, id, previous, commitState, bootState, healthState string) {
	t.Helper()
	generationPath := filepath.Join(generation.GenerationRecordsDir, id)
	record, err := generation.NewFirstInstallRecord(generation.FirstInstallRequest{
		Root: generation.RootSelection{
			RuntimeVersion: "0.1.0", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", Slot: "root-a",
			PartitionUUID: "11111111-2222-3333-4444-555555555555", RuntimeArtifactSHA256: fmt.Sprintf("%x", sha256.Sum256(moverRootImage())),
		},
		GenerationID: id,
		UKIPath:      "/efi/EFI/Linux/katl-" + id + ".efi",
		GeneratedConfext: generation.GeneratedConfext{
			Name: "katl-node", Path: filepath.Join(generationPath, "confext"), ActivationPath: "/run/confexts/katl-node",
			SHA256:        strings.Repeat("c", 64),
			Compatibility: generation.ConfextCompatibility{ID: "katlos", VersionID: "0.1.0", ConfextLevel: 1},
		},
		CreatedAt: moverTime.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("NewFirstInstallRecord(%s) error = %v", id, err)
	}
	spec := generation.SpecFromRecord(record)
	spec.PreviousGenerationID = previous
	spec.Boot.LoaderEntryPath = "loader/entries/katl-" + id + ".conf"
	confext := filepath.Join(root, spec.Confexts[0].Path)
	if err := os.MkdirAll(confext, 0o755); err != nil {
		t.Fatal(err)
	}
	if spec.Confexts[0].SHA256, err = generation.DigestDirectory(confext); err != nil {
		t.Fatal(err)
	}
	status, err := generation.NewGenerationStatus(spec, commitState, bootState, healthState, moverTime.Add(-time.Hour))
	if err != nil {
		t.Fatalf("NewGenerationStatus(%s) error = %v", id, err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatalf("WriteGeneration(%s) error = %v", id, err)
	}
	entry, err := generation.RenderEntry(generation.LoaderRequest{
		Record:    generation.RecordFromSplit(spec, status),
		MachineID: "0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatalf("RenderEntry(%s) error = %v", id, err)
	}
	for path, content := range map[string]string{
		"efi/EFI/Linux/katl-" + id + ".efi":             id,
		filepath.Join("efi", spec.Boot.LoaderEntryPath): entry.Content,
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newMoverFixture(t *testing.T) moverFixture {
	t.Helper()
	root := t.TempDir()
	writeMoverDisk(t, root)
	writeMoverGeneration(t, root, moverRunning, "", generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy)
	writeMoverGeneration(t, root, moverCandidate, moverRunning, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown)
	entry := "loader/entries/katl-" + moverRunning + ".conf"
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{
		APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind, Revision: 7,
		DefaultGenerationID: moverRunning, BootedGenerationID: moverRunning, Generation0FallbackID: moverRunning,
		DefaultBootEntry: entry, BootedBootEntry: entry, UpdatedAt: moverTime.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("WriteBootSelection() error = %v", err)
	}
	efi := efiboot.Entries{Default: "katl-" + moverRunning + ".conf"}
	set := func(target *string) generation.BootDefaultSetter {
		return func(_ string, entry string) error {
			*target = ""
			if entry != "" {
				*target = filepath.Base(entry)
			}
			return nil
		}
	}
	mover, err := generation.NewBootMover(root, generation.BootMoverOptions{
		BootID:      "boot-1",
		CommandLine: "root=PARTUUID=11111111-2222-3333-4444-555555555555 rootfstype=squashfs ro katl.generation=" + moverRunning,
		Now:         func() time.Time { return moverTime },
		ReadEFI:     func(string) (efiboot.Entries, error) { return efi, nil },
		SetDefault:  set(&efi.Default),
		SetOneShot:  set(&efi.OneShot),
	})
	if err != nil {
		t.Fatal(err)
	}
	return moverFixture{root: root, mover: mover}
}

var committed = regexp.MustCompile(`"commitState":\s*"committed"`)

// claimsCandidate reports whether the surviving boot state names the
// candidate: an intent to move, an owner marker, a selection or a status.
func claimsCandidate(t *testing.T, fs *persistedrecord.CrashFS, root string) bool {
	t.Helper()
	if _, ok := fs.Read(filepath.Join(root, bootState, "move-intent.json")); ok {
		return true
	}
	if _, ok := fs.Read(filepath.Join(root, bootState, "owners", moverCandidate)); ok {
		return true
	}
	if data, ok := fs.Read(filepath.Join(root, bootState, "selection.json")); ok && len(data) > 0 {
		scratch := t.TempDir()
		path, err := generation.BootSelectionPath(scratch)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if selection, err := generation.ReadBootSelection(scratch); err == nil && (selection.DefaultGenerationID == moverCandidate || selection.TrialGenerationID == moverCandidate) {
			return true
		}
	}
	status, ok := fs.Read(filepath.Join(root, generation.GenerationRecordsDir, moverCandidate, "status.json"))
	return ok && committed.Match(status)
}

func seedForeignState(root string, fs *persistedrecord.CrashFS) {
	fs.Mount(filepath.Join(root, "var"))
	fs.Mount(filepath.Join(root, "efi"))
	fs.SeedVolatile(filepath.Join(root, foreignState.written), foreignState.content)
	fs.SeedVolatileRename(filepath.Join(root, foreignState.renamedFrom), filepath.Join(root, foreignState.renamed), foreignState.content)
	fs.SeedVolatileRemoval(filepath.Join(root, foreignState.removed), foreignState.content)
}

func checkForeignStateDurable(t *testing.T, fs *persistedrecord.CrashFS, root string) {
	t.Helper()
	if got, ok := fs.Read(filepath.Join(root, foreignState.written)); !ok || !bytes.Equal(got, foreignState.content) {
		t.Errorf("boot state names %s, but %s is %q (present %v)", moverCandidate, foreignState.written, got, ok)
	}
	if _, ok := fs.Read(filepath.Join(root, foreignState.renamed)); !ok {
		t.Errorf("boot state names %s, but the rename to %s was lost", moverCandidate, foreignState.renamed)
	}
	if _, ok := fs.Read(filepath.Join(root, foreignState.renamedFrom)); ok {
		t.Errorf("boot state names %s, but %s is back", moverCandidate, foreignState.renamedFrom)
	}
	if _, ok := fs.Read(filepath.Join(root, foreignState.removed)); ok {
		t.Errorf("boot state names %s, but the removed %s is back", moverCandidate, foreignState.removed)
	}
}

// A boot target is a claim about the state it boots into. The state
// partition and the ESP are separate filesystems: once any boot record names
// the candidate, everything other programs wrote to the state partition must
// have survived the crash too.
func TestBootMoveStateDurableBeforeTarget(t *testing.T) {
	for name, move := range map[string]func(*generation.BootMover) error{
		"promote live": func(m *generation.BootMover) error {
			return m.PromoteLive(generation.LivePromotionRequest{GenerationID: moverCandidate, OperationID: "join-1", Now: moverTime})
		},
		"arm trial": func(m *generation.BootMover) error {
			_, err := m.ArmTrial(generation.TrialRequest{OperationID: "apply-1", GenerationID: moverCandidate, Reason: "test", Now: moverTime})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var root string
			persistedrecord.CrashEachStepOnDisk(t, func(t *testing.T) func() error {
				fixture := newMoverFixture(t)
				root = fixture.root
				return func() error { return move(fixture.mover) }
			}, func(fs *persistedrecord.CrashFS) {
				seedForeignState(root, fs)
			}, func(t *testing.T, fs *persistedrecord.CrashFS, returned bool) {
				claimed := claimsCandidate(t, fs, root)
				if returned && !claimed {
					t.Fatalf("the move returned but no surviving boot record names %s", moverCandidate)
				}
				if claimed {
					checkForeignStateDurable(t, fs, root)
				}
			})
		})
	}
}

// A barrier failure leaves the move unstarted: no owner marker, no intent,
// and the selection and statuses as they were.
func TestBootMoveBarrierFailure(t *testing.T) {
	fixture := newMoverFixture(t)
	selectionBefore, err := generation.ReadBootSelection(fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	_, statusBefore, err := generation.ReadGeneration(fixture.root, moverCandidate)
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("syncfs: input/output error")
	persistedrecord.InterceptSyncFilesystem(t, func(string) error { return cause })

	err = fixture.mover.PromoteLive(generation.LivePromotionRequest{GenerationID: moverCandidate, OperationID: "join-1", Now: moverTime})

	if !errors.Is(err, cause) {
		t.Fatalf("PromoteLive() error = %v, want the barrier failure", err)
	}
	for _, path := range []string{filepath.Join(bootState, "move-intent.json"), filepath.Join(bootState, "owners", moverCandidate)} {
		if _, err := os.Stat(filepath.Join(fixture.root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists after a barrier failure (%v)", path, err)
		}
	}
	selectionAfter, err := generation.ReadBootSelection(fixture.root)
	if err != nil || selectionAfter.Revision != selectionBefore.Revision || selectionAfter.DefaultGenerationID != moverRunning {
		t.Errorf("selection after a barrier failure = revision %d default %s (%v), want unchanged", selectionAfter.Revision, selectionAfter.DefaultGenerationID, err)
	}
	_, statusAfter, err := generation.ReadGeneration(fixture.root, moverCandidate)
	if err != nil || statusAfter.CommitState != statusBefore.CommitState || len(statusAfter.StatusTransitions) != len(statusBefore.StatusTransitions) {
		t.Errorf("candidate status after a barrier failure = %s (%v), want unchanged %s", statusAfter.CommitState, err, statusBefore.CommitState)
	}
}

// moverRootImage is a minimal squashfs superblock, enough for the
// bootability check to identify the runtime in the root slot.
func moverRootImage() []byte {
	content := "boot mover runtime"
	image := make([]byte, 4096)
	copy(image, "hsqs")
	binary.LittleEndian.PutUint64(image[40:48], uint64(96+len(content)))
	copy(image[96:], content)
	return image
}

// writeMoverDisk describes the running root as partition 1 of a disk in
// /sys, with the runtime image in its root slot.
func writeMoverDisk(t *testing.T, root string) {
	t.Helper()
	write := func(path string, data []byte) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(path, target string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	var stat unix.Stat_t
	if err := unix.Stat(root, &stat); err != nil {
		t.Fatal(err)
	}
	sys := filepath.Join(root, "sys")
	disk := filepath.Join(sys, "devices", "vda")
	write(filepath.Join(disk, "diskseq"), []byte("17\n"))
	for i, part := range []struct{ label, uuid string }{
		{"KATL_ROOT_A", "11111111-2222-3333-4444-555555555555"},
		{"KATL_ROOT_B", "22222222-2222-3333-4444-555555555555"},
		{"KATL_ESP", "33333333-2222-3333-4444-555555555555"},
		{"KATL_STATE", "44444444-2222-3333-4444-555555555555"},
	} {
		name := fmt.Sprintf("vda%d", i+1)
		dir := filepath.Join(disk, name)
		write(filepath.Join(dir, "partition"), []byte{byte('1' + i)})
		write(filepath.Join(dir, "uevent"), fmt.Appendf(nil, "DEVNAME=%s\nPARTN=%d\nPARTNAME=%s\nPARTUUID=%s\n", name, i+1, part.label, part.uuid))
		link(filepath.Join(sys, "class", "block", name), dir)
	}
	link(filepath.Join(sys, "dev", "block", fmt.Sprintf("%d:%d", unix.Major(uint64(stat.Dev)), unix.Minor(uint64(stat.Dev)))), filepath.Join(disk, "vda1"))
	write(filepath.Join(root, "dev", "vda1"), moverRootImage())
}
