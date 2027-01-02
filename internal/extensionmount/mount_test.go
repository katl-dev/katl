package extensionmount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const generationID = "2026.12.31-001"

func TestActivateMountsOnlyABIExtensions(t *testing.T) {
	root := t.TempDir()
	// The same names are used by both, so nothing but the recorded artifact
	// kind tells them apart.
	refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind, "legacy": "katl.system-extension.v1"})
	record := generation.Record{}
	spec, status, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		t.Fatal(err)
	}
	record = generation.RecordFromSplit(spec, status)
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: map[string]string{
		"usr/bin/chronyc":                                      "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/lib/systemd/system/chronyd.service":               "[Service]\n",
		"usr/lib/systemd/system/chronyd.service.d/a.conf":      "[Unit]\n",
		"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n",
		"opt/katl/chrony/bin/chronyc":                          "program\n",
	}}

	if _, err := generation.ApplyActivation(root, record); err != nil {
		t.Fatalf("ApplyActivation() error = %v", err)
	}
	for range 2 {
		if err := Activate(t.Context(), root, generationID, commands); err != nil {
			t.Fatalf("Activate() error = %v", err)
		}
	}

	merged, err := os.ReadDir(filepath.Join(root, "run/extensions"))
	if err != nil || len(merged) != 1 || merged[0].Name() != "legacy.raw" {
		t.Fatalf("merged sysexts = %v, %v, want only the legacy one", merged, err)
	}
	mount := "/run/katl/extensions/chrony/" + refs["chrony"].SHA256
	if !slices.Equal(commands.mounted, []string{mount}) {
		t.Fatalf("mounted = %v, want only %s", commands.mounted, mount)
	}
	for link, want := range map[string]string{
		"run/katl/prefixes/chrony": mount + "/opt/katl/chrony",
		"run/katl/bin/chronyc":     "/opt/katl/chrony/bin/chronyc",
	} {
		if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != want {
			t.Errorf("link %s = %q, %v, want %q", link, got, err, want)
		}
	}
	for _, unit := range []string{"chronyd.service", "chronyd.service.d/a.conf"} {
		if _, err := os.Stat(filepath.Join(root, "run/systemd/system", unit)); err != nil {
			t.Errorf("unit %s was not provided: %v", unit, err)
		}
	}
	extension := generation.MountedExtension{ID: "chrony", Ref: refs["chrony"]}
	if failures := observed(t, root, extension); len(failures) != 0 {
		t.Fatalf("failures = %v, want none", failures)
	}
}

func TestActivateRefusesBeforeProviding(t *testing.T) {
	for name, test := range map[string]struct {
		image   map[string]string
		tamper  bool
		flags   string
		wantErr string
	}{
		"image differs from its digest": {tamper: true, wantErr: "SHA-256 mismatch"},
		"mount stays writable":          {flags: "rw,relatime", wantErr: "is not ro"},
		"entry nothing provides": {
			image:   map[string]string{"usr/lib/udev/rules.d/a.rules": "", "usr/bin/x": "-> ../../opt/katl/chrony/x"},
			wantErr: "does not yet provide",
		},
		"command leaves the prefix": {image: map[string]string{"usr/bin/x": "-> ../../usr/bin/bash"}, wantErr: "not a relative link into"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind})
			if test.tamper {
				write(t, filepath.Join(root, refs["chrony"].Path), "other\n")
			}
			commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: test.image, flags: test.flags}

			err := Activate(t.Context(), root, generationID, commands)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Activate() error = %v, want %q", err, test.wantErr)
			}
			if test.tamper && len(commands.mounted) != 0 {
				t.Fatalf("an unverified image was mounted at %v", commands.mounted)
			}
			if _, err := os.Lstat(filepath.Join(root, "run/katl/bin/x")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused extension provided a command: %v", err)
			}
		})
	}
}

// Rollback does not depend on the records attachment, so an extension whose
// class cannot be read is merged.
func TestActivateMergesWithUnreadableRecords(t *testing.T) {
	for name, attachment := range map[string]string{
		"damaged":       "not json\n",
		"newer release": `{"recordType":"` + generation.ExtensionRecordsRecordType + `","recordVersion":1000000,"data":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind})
			records := filepath.Join(root, "var/lib/katl/generations", generationID, "extensions.json")
			if _, err := os.Stat(records); err != nil {
				t.Fatal(err)
			}
			write(t, records, attachment)
			spec, status, err := generation.ReadGeneration(root, generationID)
			if err != nil {
				t.Fatal(err)
			}
			commands := &fakeMounts{t: t, root: root}

			if _, err := generation.ApplyActivation(root, generation.RecordFromSplit(spec, status)); err != nil {
				t.Fatalf("ApplyActivation() error = %v", err)
			}
			if err := Activate(t.Context(), root, generationID, commands); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}

			if _, err := os.Lstat(filepath.Join(root, "run/extensions/chrony.raw")); err != nil {
				t.Fatalf("sysext was not merged: %v", err)
			}
			if len(commands.mounted) != 0 {
				t.Fatalf("mounted = %v, want nothing", commands.mounted)
			}
		})
	}
}

func TestWithdrawal(t *testing.T) {
	first := map[string]string{
		"usr/bin/chronyc":                                         "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/bin/moved":                                           "-> ../../opt/katl/chrony/bin/old",
		"usr/bin/chrony-helper":                                   "-> ../../opt/katl/chrony/bin/helper",
		"usr/lib/systemd/system/chronyd.service":                  "[Service]\n",
		"usr/lib/systemd/system/chronyd.service.d/a.conf":         "[Unit]\n",
		"usr/lib/systemd/system/wait.service":                     "[Service]\n",
		"usr/lib/systemd/system/wait.service.d/a.conf":            "[Unit]\n",
		"usr/lib/systemd/system/poll@.service":                    "[Service]\n",
		"usr/lib/systemd/system/containerd.service.d/chrony.conf": "[Unit]\n",
		"opt/katl/chrony/bin/chronyc":                             "program\n",
	}
	second := map[string]string{
		"usr/bin/moved":                          "-> ../../opt/katl/chrony/bin/new",
		"usr/bin/chronyc":                        "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/lib/systemd/system/chronyd.service": "[Service]\nType=notify\n",
		"opt/katl/chrony/bin/chronyc":            "program\n",
	}

	for name, test := range map[string]struct {
		remove   bool
		noPrefix bool
		units    []string
		gone     []string
		kept     []string
	}{
		"next version": {
			units: []string{"poll@.service", "wait.service"},
			gone: []string{
				"run/systemd/system/wait.service", "run/systemd/system/poll@.service",
				"run/systemd/system/chronyd.service.d", "run/systemd/system/wait.service.d/a.conf",
				"run/systemd/system/containerd.service.d", "run/katl/bin/chrony-helper",
			},
			kept: []string{"run/systemd/system/chronyd.service", "run/katl/bin/chronyc", "run/katl/prefixes/chrony"},
		},
		"next version without a prefix": {
			noPrefix: true,
			units:    []string{"chronyd.service", "poll@.service", "wait.service"},
			gone:     []string{"run/katl/prefixes/chrony", "run/katl/bin/chronyc"},
		},
		"removal": {
			remove: true,
			units:  []string{"chronyd.service", "poll@.service", "wait.service"},
			gone: []string{
				"run/systemd/system/chronyd.service", "run/systemd/system/wait.service",
				"run/katl/bin/chronyc", "run/katl/bin/chrony-helper", "run/katl/prefixes/chrony",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "proc/self/mountinfo"), "")
			previous := writeImage(t, root, "first")
			next := writeImage(t, root, "second")
			nextImage := second
			if test.noPrefix {
				nextImage = map[string]string{"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n"}
			}
			commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, images: map[string]map[string]string{
				previous.Ref.SHA256: first,
				next.Ref.SHA256:     nextImage,
			}}
			for _, dir := range []string{prefixDir, commandDir, unitDir} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := activate(t.Context(), root, previous, commands); err != nil {
				t.Fatalf("activate() error = %v", err)
			}
			// An operator's drop-in can be in /etc, or beside a provided one.
			operator := []string{"etc/systemd/system/wait.service.d/op.conf", "run/systemd/system/wait.service.d/op.conf"}
			for _, file := range operator {
				write(t, filepath.Join(root, file), "[Unit]\n")
			}
			target := &next
			if test.remove {
				target = nil
			}

			withdrawal, err := PlanWithdrawal(t.Context(), root, previous, target, commands)
			if err != nil {
				t.Fatalf("PlanWithdrawal() error = %v", err)
			}
			if !slices.Equal(withdrawal.Units, test.units) {
				t.Errorf("Units = %v, want %v", withdrawal.Units, test.units)
			}
			// The caller stops the units first, so planning removes nothing.
			for _, unit := range withdrawal.Units {
				if _, err := os.Stat(filepath.Join(root, unitDir, unit)); err != nil {
					t.Errorf("unit %s cannot be stopped: %v", unit, err)
				}
			}
			for range 2 {
				if err := withdrawal.Remove(); err != nil {
					t.Fatalf("Remove() error = %v", err)
				}
			}
			repeated, err := PlanWithdrawal(t.Context(), root, previous, target, commands)
			if err != nil || len(repeated.Units) != 0 {
				t.Errorf("PlanWithdrawal() after removal = %v, %v, want no units", repeated.Units, err)
			}
			for _, file := range test.gone {
				if _, err := os.Lstat(filepath.Join(root, file)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s remains: %v", file, err)
				}
			}
			for _, file := range append(test.kept, operator...) {
				if _, err := os.Lstat(filepath.Join(root, file)); err != nil {
					t.Errorf("%s was removed: %v", file, err)
				}
			}
			if test.remove || test.noPrefix {
				return
			}
			if err := activate(t.Context(), root, next, commands); err != nil {
				t.Fatalf("activate(next) error = %v", err)
			}
			if got, err := os.Readlink(filepath.Join(root, "run/katl/bin/moved")); err != nil || got != "/opt/katl/chrony/bin/new" {
				t.Errorf("command moved = %q, %v, want the next version's target", got, err)
			}
		})
	}
}

func TestPlanWithdrawalRefusesNext(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	previous := writeImage(t, root, "first")
	next := writeImage(t, root, "second")
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, images: map[string]map[string]string{
		previous.Ref.SHA256: {"usr/lib/systemd/system/chronyd.service": "[Service]\n"},
		next.Ref.SHA256:     {"usr/lib/udev/rules.d/a.rules": ""},
	}}
	if err := os.MkdirAll(filepath.Join(root, unitDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := activate(t.Context(), root, previous, commands); err != nil {
		t.Fatalf("activate() error = %v", err)
	}

	if _, err := PlanWithdrawal(t.Context(), root, previous, &next, commands); err == nil {
		t.Fatal("PlanWithdrawal() accepted an image with an entry nothing provides")
	}

	if _, err := os.Stat(filepath.Join(root, unitDir, "chronyd.service")); err != nil {
		t.Errorf("unit was removed: %v", err)
	}
}

// writeImage writes an image file of extension chrony.
func writeImage(t *testing.T, root, version string) generation.MountedExtension {
	t.Helper()
	content := version + " image\n"
	sum := sha256.Sum256([]byte(content))
	ref := generation.ExtensionRef{Path: "/var/lib/katl/images/" + version + ".raw", SHA256: hex.EncodeToString(sum[:])}
	write(t, filepath.Join(root, ref.Path), content)
	return generation.MountedExtension{ID: "chrony", Ref: ref}
}

// writeGeneration writes a generation that selects one sysext per name, each
// recorded with the given artifact kind.
func writeGeneration(t *testing.T, root string, kinds map[string]string, claims ...extensionfacts.Claim) map[string]generation.ExtensionRef {
	t.Helper()
	generation.SetWriterVersion("test")
	refs := map[string]generation.ExtensionRef{}
	var sysexts []generation.ExtensionRef
	records := &generation.ExtensionRecords{}
	for name, kind := range kinds {
		content := name + " image\n"
		sum := sha256.Sum256([]byte(content))
		ref := generation.ExtensionRef{
			Name:           name,
			Path:           "/var/lib/katl/generations/" + generationID + "/sysext/" + name + ".raw",
			ActivationPath: "/run/extensions/" + name + ".raw",
			SHA256:         hex.EncodeToString(sum[:]),
			Architecture:   "x86_64",
			Compatibility:  generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
		}
		write(t, filepath.Join(root, ref.Path), content)
		refs[name] = ref
		sysexts = append(sysexts, ref)
		records.Extensions = append(records.Extensions, generation.ExtensionEntry{
			Repository:           "registry.example/" + name,
			OCIManifestDigest:    "sha256:" + ref.SHA256,
			BundleManifestDigest: "sha256:" + ref.SHA256,
			Payloads:             []generation.ExtensionPayload{{FileName: name + ".raw", Role: "systemd-sysext", SHA256: ref.SHA256}},
			Record: extensionfacts.Record{ArtifactKind: kind, Claims: claims, Images: []extensionfacts.Image{{
				FileName:      name + ".raw",
				Class:         extensionrecord.Sysext,
				ReleaseRecord: extensionrecord.Record{extensionrecord.ID: "katlos"},
				Paths:         pathinventory.Inventory{},
			}}},
		})
	}
	spec := generation.SpecFromRecord(generation.Record{
		APIVersion:     generation.APIVersion,
		Kind:           generation.Kind,
		GenerationID:   generationID,
		RuntimeVersion: "2026.12.31",
		Root:           generation.RootSelection{Slot: "A", PartitionUUID: "11111111-1111-1111-1111-111111111111", RuntimeVersion: "2026.12.31", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64)},
		Boot:           generation.BootSelection{UKIPath: "EFI/Linux/katl.efi", LoaderEntryPath: "loader/entries/katl-" + generationID + ".conf"},
		Sysexts:        sysexts,
		CreatedAt:      time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	})
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, *records); err != nil {
		t.Fatalf("WriteGeneration() error = %v", err)
	}
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	return refs
}

// fakeMounts stands in for systemd-dissect and mount: it unpacks an image at
// the mount point and reports the mount in mountinfo.
type fakeMounts struct {
	t    *testing.T
	root string
	// image is the content of every image, unless images holds one for the
	// digest in the mount point.
	image   map[string]string
	images  map[string]map[string]string
	flags   string
	mounted []string
	devices int
	pending map[string]string
}

func (f *fakeMounts) Run(_ context.Context, name string, args ...string) error {
	target := args[len(args)-1]
	mount := strings.TrimPrefix(target, f.root)
	if name == "mountpoint" || name == "umount" || args[0] == "--umount" {
		return f.release(name, target, mount)
	}
	if name == "systemd-dissect" {
		f.mounted = append(f.mounted, mount)
		// The image is attached when it is dissected, and the remount that
		// follows reports the mount of its device.
		f.devices++
		number := fmt.Sprintf("7:%d", f.devices)
		attach(f.t, f.root, number, strings.TrimPrefix(args[len(args)-2], f.root))
		f.pending[mount] = number
		image := f.image
		if content, ok := f.images[filepath.Base(mount)]; ok {
			image = content
		}
		for path, content := range image {
			full := filepath.Join(target, path)
			if link, ok := strings.CutPrefix(content, "-> "); ok {
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					f.t.Fatal(err)
				}
				if err := os.Symlink(link, full); err != nil {
					f.t.Fatal(err)
				}
				continue
			}
			write(f.t, full, content)
		}
		return os.MkdirAll(target, 0o755)
	}
	flags := f.flags
	if flags == "" {
		flags = "ro,nosuid,nodev,relatime"
	}
	info := filepath.Join(f.root, "proc/self/mountinfo")
	mounts, err := os.ReadFile(info)
	if err != nil {
		f.t.Fatal(err)
	}
	// Each image has its own loop device, which a bind of it shares.
	var device string
	if source := args[len(args)-2]; slices.Contains(args, "--bind") {
		for line := range strings.Lines(string(mounts)) {
			if fields := strings.Fields(line); fields[4] == strings.TrimPrefix(source, f.root) {
				device = fields[2]
			}
		}
	} else {
		for line := range strings.Lines(string(mounts)) {
			if fields := strings.Fields(line); fields[4] == mount {
				device = fields[2]
			}
		}
		if device == "" {
			device = f.pending[mount]
		}
	}
	write(f.t, info, string(mounts)+"90 1 "+device+" / "+mount+" "+flags+" shared:1 - erofs /dev/loop0 ro\n")
	return nil
}

// attach makes the block device with this number a loop device over image.
func attach(t *testing.T, root, number, image string) {
	t.Helper()
	name := "loop" + strings.TrimPrefix(number, "7:")
	device := filepath.Join(root, "sys/devices/virtual/block", name)
	write(t, filepath.Join(device, "loop/backing_file"), image+"\n")
	content, err := os.ReadFile(filepath.Join(root, image))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "dev", name), string(content))
	link := filepath.Join(root, "sys/dev/block", number)
	if _, err := os.Lstat(link); err != nil {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(device, link); err != nil {
			t.Fatal(err)
		}
	}
}

// release answers whether mount is in the mount table, and takes it out.
func (f *fakeMounts) release(name, target, mount string) error {
	info := filepath.Join(f.root, "proc/self/mountinfo")
	data, err := os.ReadFile(info)
	if err != nil {
		f.t.Fatal(err)
	}
	var kept strings.Builder
	var found bool
	for line := range strings.Lines(string(data)) {
		if strings.Fields(line)[4] == mount {
			found = true
			continue
		}
		kept.WriteString(line)
	}
	if name == "mountpoint" {
		if !found {
			return exitStatus(32)
		}
		return nil
	}
	write(f.t, info, kept.String())
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return os.Mkdir(target, 0o755)
}

type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e exitStatus) ExitCode() int { return int(e) }

func observed(t *testing.T, root string, extension generation.MountedExtension) []string {
	t.Helper()
	failures, _, err := observeExtension(root, extension, false)
	if err != nil {
		t.Fatalf("observeExtension() error = %v", err)
	}
	return failures
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReplacedUnitMask(t *testing.T) {
	const unit = "systemd-timesyncd.service"
	root := t.TempDir()
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	previous := writeImage(t, root, "first")
	previous.ReplacedUnits = []string{unit}
	kept := writeImage(t, root, "second")
	kept.ReplacedUnits = []string{unit}
	dropped := writeImage(t, root, "second")
	image := map[string]string{
		"usr/lib/systemd/system/chronyd.service":               "[Service]\n",
		"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n",
	}
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, images: map[string]map[string]string{previous.Ref.SHA256: image, kept.Ref.SHA256: image}}
	if err := os.MkdirAll(filepath.Join(root, unitDir), 0o755); err != nil {
		t.Fatal(err)
	}
	mask := filepath.Join(root, unitDir, unit)

	for range 2 {
		if err := activate(t.Context(), root, previous, commands); err != nil {
			t.Fatalf("activate() error = %v", err)
		}
	}
	if target, err := os.Readlink(mask); err != nil || target != "/dev/null" {
		t.Fatalf("mask = %q, %v, want /dev/null", target, err)
	}
	masked := func() bool {
		t.Helper()
		return !slices.Contains(observed(t, root, previous), "replaced unit "+unit+" is not masked")
	}
	if !masked() {
		t.Error("the masked unit is reported as not masked")
	}
	if err := os.Remove(mask); err != nil {
		t.Fatal(err)
	}
	if masked() {
		t.Error("the missing mask is not reported")
	}
	write(t, mask, "[Service]\n")
	if masked() {
		t.Error("a unit file in place of the mask is not reported")
	}
	if err := activate(t.Context(), root, previous, commands); err == nil {
		t.Error("activate() accepted a unit file in place of the mask")
	}
	if err := os.Remove(mask); err != nil {
		t.Fatal(err)
	}
	if err := activate(t.Context(), root, previous, commands); err != nil {
		t.Fatalf("activate() error = %v", err)
	}

	for _, test := range []struct {
		name   string
		next   *generation.MountedExtension
		masked bool
	}{
		{name: "next version still replaces", next: &kept, masked: true},
		{name: "next version no longer replaces", next: &dropped},
		{name: "removal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := activate(t.Context(), root, previous, commands); err != nil {
				t.Fatalf("activate() error = %v", err)
			}
			withdrawal, err := PlanWithdrawal(t.Context(), root, previous, test.next, commands)
			if err != nil {
				t.Fatalf("PlanWithdrawal() error = %v", err)
			}
			if err := withdrawal.Remove(); err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
			if _, err := os.Lstat(mask); (err == nil) != test.masked {
				t.Errorf("mask remains: %v, want %v", err == nil, test.masked)
			}
		})
	}
}

func TestMountedExtensionsCarryTheirReplacedUnits(t *testing.T) {
	root := t.TempDir()
	refs := writeGeneration(t, root, map[string]string{"chrony": "katl.system-extension.v3"},
		extensionfacts.Claim{Kind: "state-directory", Name: "chrony"},
		extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"},
	)

	mounted, err := generation.MountedExtensions(root, generationID, []generation.ExtensionRef{refs["chrony"]})

	if err != nil || !slices.Equal(generation.ReplacedUnits(mounted), []string{"systemd-timesyncd.service"}) {
		t.Fatalf("replaced units = %v, %v", generation.ReplacedUnits(mounted), err)
	}
}

func TestActivateExtensionsLeavesTheOthers(t *testing.T) {
	root := t.TempDir()
	refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind, "bird": extensionfacts.ABIArtifactKind})
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: map[string]string{"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n"}}

	if err := ActivateExtensions(t.Context(), root, generationID, []string{"chrony"}, commands); err != nil {
		t.Fatalf("ActivateExtensions() error = %v", err)
	}

	want := []string{"/run/katl/extensions/chrony/" + refs["chrony"].SHA256}
	if !slices.Equal(commands.mounted, want) {
		t.Fatalf("mounted = %v, want %v", commands.mounted, want)
	}
}

// A switch that stopped part way leaves entries of another image of the same
// extension behind, and the next activation meets them.
func TestActivateOverEntriesAtItsPaths(t *testing.T) {
	const (
		replaced = "systemd-timesyncd.service"
		command  = "run/katl/bin/chronyc"
		unit     = "run/systemd/system/chronyd.service"
		dropIn   = "run/systemd/system/chronyd.service.d"
	)
	image := map[string]string{
		"usr/bin/chronyc":                                 "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/lib/systemd/system/chronyd.service":          "[Service]\n",
		"usr/lib/systemd/system/chronyd.service.d/a.conf": "[Unit]\n",
		"opt/katl/chrony/bin/chronyc":                     "program\n",
	}
	for name, test := range map[string]struct {
		leave   func(t *testing.T, root string)
		wantErr string
	}{
		"command of another image": {leave: func(t *testing.T, root string) {
			link(t, "/opt/katl/chrony/sbin/chronyc", filepath.Join(root, command))
		}},
		"mask at a unit path": {leave: func(t *testing.T, root string) {
			link(t, "/dev/null", filepath.Join(root, unit))
		}},
		"link at a unit path": {leave: func(t *testing.T, root string) {
			link(t, filepath.Join(root, "other"), filepath.Join(root, unit))
		}},
		"command of another extension": {
			leave: func(t *testing.T, root string) {
				link(t, "/opt/katl/bird/bin/chronyc", filepath.Join(root, command))
			},
			wantErr: "/run/katl/bin/chronyc exists",
		},
		"file at a command path": {
			leave:   func(t *testing.T, root string) { write(t, filepath.Join(root, command), "other\n") },
			wantErr: "/run/katl/bin/chronyc exists",
		},
		"unit file at a mask path": {
			leave: func(t *testing.T, root string) {
				write(t, filepath.Join(root, unitDir, replaced), "[Service]\n")
			},
			wantErr: "/run/systemd/system/" + replaced + " exists",
		},
		"link at a mask path": {
			leave: func(t *testing.T, root string) {
				link(t, filepath.Join(root, "other"), filepath.Join(root, unitDir, replaced))
			},
			wantErr: "/run/systemd/system/" + replaced + " exists",
		},
		"link at a drop-in directory": {
			leave: func(t *testing.T, root string) {
				link(t, root, filepath.Join(root, dropIn))
			},
			wantErr: "chronyd.service.d is a link",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "proc/self/mountinfo"), "")
			write(t, filepath.Join(root, "other"), "other\n")
			extension := writeImage(t, root, "first")
			extension.ReplacedUnits = []string{replaced}
			for _, dir := range []string{prefixDir, commandDir, unitDir} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			test.leave(t, root)

			err := activate(t.Context(), root, extension, &fakeMounts{t: t, root: root, pending: map[string]string{}, image: image})

			if data, err := os.ReadFile(filepath.Join(root, "other")); err != nil || string(data) != "other\n" {
				t.Errorf("link target = %q, %v, want it untouched", data, err)
			}
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("activate() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("activate() error = %v", err)
			}
			if got, err := os.Readlink(filepath.Join(root, command)); err != nil || got != "/opt/katl/chrony/bin/chronyc" {
				t.Errorf("command = %q, %v, want this image's target", got, err)
			}
			info, err := os.Lstat(filepath.Join(root, unit))
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
				t.Fatalf("unit = %v, %v, want a regular file", info, err)
			}
			if data, err := os.ReadFile(filepath.Join(root, unit)); err != nil || string(data) != "[Service]\n" {
				t.Errorf("unit = %q, %v", data, err)
			}
		})
	}
}

// A unit that the service manager has open keeps its whole content.
func TestActivateReplacesUnitFiles(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	unit := filepath.Join(root, unitDir, "chronyd.service")
	write(t, unit, "old\n")
	held := filepath.Join(root, "held")
	if err := os.Link(unit, held); err != nil {
		t.Fatal(err)
	}
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: map[string]string{"usr/lib/systemd/system/chronyd.service": "new\n"}}

	if err := activate(t.Context(), root, writeImage(t, root, "first"), commands); err != nil {
		t.Fatalf("activate() error = %v", err)
	}

	if data, err := os.ReadFile(held); err != nil || string(data) != "old\n" {
		t.Errorf("replaced file = %q, %v, want it unchanged", data, err)
	}
	if data, err := os.ReadFile(unit); err != nil || string(data) != "new\n" {
		t.Errorf("unit = %q, %v", data, err)
	}
}

func TestWithdrawalLeavesWhatTheImageDidNotProvide(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, root, unit string){
		"mask":          func(t *testing.T, _, unit string) { link(t, "/dev/null", unit) },
		"other content": func(t *testing.T, _, unit string) { write(t, unit, "other\n") },
		"link to the same content": func(t *testing.T, root, unit string) {
			write(t, filepath.Join(root, "other"), "[Service]\n")
			link(t, filepath.Join(root, "other"), unit)
		},
	} {
		for _, when := range []string{"before planning", "after planning"} {
			t.Run(name+" "+when, func(t *testing.T) {
				root := t.TempDir()
				write(t, filepath.Join(root, "proc/self/mountinfo"), "")
				previous := writeImage(t, root, "first")
				commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: map[string]string{"usr/lib/systemd/system/chronyd.service": "[Service]\n"}}
				if err := activate(t.Context(), root, previous, commands); err != nil {
					t.Fatalf("activate() error = %v", err)
				}
				unit := filepath.Join(root, unitDir, "chronyd.service")
				change := func() {
					if err := os.Remove(unit); err != nil {
						t.Fatal(err)
					}
					replace(t, root, unit)
				}
				if when == "before planning" {
					change()
				}

				withdrawal, err := PlanWithdrawal(t.Context(), root, previous, nil, commands)
				if err != nil {
					t.Fatalf("PlanWithdrawal() error = %v", err)
				}
				if when == "before planning" && len(withdrawal.Units) != 0 {
					t.Errorf("Units = %v, want none", withdrawal.Units)
				}
				if when == "after planning" {
					change()
				}
				if err := withdrawal.Remove(); err != nil {
					t.Fatalf("Remove() error = %v", err)
				}

				if _, err := os.Lstat(unit); err != nil {
					t.Errorf("entry was removed: %v", err)
				}
			})
		}
	}
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}
