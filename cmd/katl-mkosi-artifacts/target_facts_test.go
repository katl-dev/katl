package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestRuntimeTargetFactsReleaseCheck(t *testing.T) {
	write := func(t *testing.T, root, path, content string) {
		t.Helper()
		writeFactsFixtureFile(t, root, path, []byte(content))
	}
	const shared = "usr/lib64/systemd/libsystemd-shared-"
	tests := []struct {
		name     string
		flavour  string
		change   func(*testing.T, string)
		handler  string   // a base handler beside crun, present when the facts are measured
		reserved []string // the reserved handler names of a root that passes
		want     string
	}{
		{name: "patch bumps", flavour: "standard", reserved: []string{"crun", "runc"}},
		{name: "lts", flavour: "lts", reserved: []string{"crun", "runc"}},
		{name: "second base handler", flavour: "standard", handler: "kata", reserved: []string{"crun", "kata", "runc"}},
		{name: "base defines a compiled-in handler", flavour: "standard", handler: "runc", reserved: []string{"crun", "runc"}},
		{name: "systemd", flavour: "standard", change: func(t *testing.T, root string) {
			if err := os.Rename(filepath.Join(root, shared+"262.2-3.fc45.so"), filepath.Join(root, shared+"263.1-1.fc45.so")); err != nil {
				t.Fatal(err)
			}
			writeFactsFixtureFile(t, root, "usr/lib/systemd/systemd", systemdFixture(t, "libsystemd-shared-263.1-1.fc45.so"))
		}, want: "target facts: interface systemd: shipped 262, root 263"},
		{name: "containerd config", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "etc/containerd/config.toml", "version = 3\n")
		}, want: "target facts: interface containerd.config: shipped 4, root 3"},
		{name: "containerd shim", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "usr/bin/containerd", "\x00v2.3.8\x00containerd.task.v3.Task")
		}, want: "target facts: interface containerd.shim: shipped [2 3], root [3]"},
		{name: "ambiguous systemd library", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, shared+"263.1-1.fc45.so", "")
		}, want: "target facts: systemd needs libsystemd-shared-262.2-3.fc45.so, root contains"},
		{name: "rc systemd", flavour: "standard", change: func(t *testing.T, root string) {
			writeFactsFixtureFile(t, root, "usr/lib/systemd/systemd", systemdFixture(t, "libsystemd-shared-263~rc1-1.fc45.so"))
		}, want: "target facts: invalid systemd shared library name"},
		{name: "string TOML version", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "etc/containerd/config.toml", "version = \"4\"\n")
		}, want: "requires a top-level integer version"},
		{name: "case-sensitive TOML version", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "etc/containerd/config.toml", "Version = 4\n")
		}, want: "requires a top-level integer version"},
		{name: "nested TOML version", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "etc/containerd/config.toml", "[plugins]\nversion = 4\n")
		}, want: "requires a top-level integer version"},
		{name: "group drift", flavour: "standard", change: func(t *testing.T, root string) {
			write(t, root, "etc/group", "root:x:0:\n")
		}, want: "target facts: base groups disagree with root"},
		{name: "policy drift", flavour: "standard", change: func(t *testing.T, root string) {
			facts, err := targetfacts.Read(root)
			if err != nil {
				t.Fatal(err)
			}
			facts.Policy.ReservedHandlerNames = append(facts.Policy.ReservedHandlerNames, "example")
			if err := writeJSON(filepath.Join(root, targetfacts.RecordPath), facts, root); err != nil {
				t.Fatal(err)
			}
		}, want: "target facts: extension policy disagrees"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			work := t.TempDir()
			var extraHandlers []string
			if tt.handler != "" {
				extraHandlers = []string{tt.handler}
			}
			root, cfg := prepareRuntimeFactsFixture(t, work, tt.flavour, extraHandlers...)
			if tt.change != nil {
				tt.change(t, root)
			}
			packFactsFixture(t, root, cfg.RuntimeRoot, "-e", "usr/lib/sysimage/rpm")
			digest := &bytes.Buffer{}
			if err := runWriteRuntimeRoot([]string{"--artifact", cfg.RuntimeRoot}, digest, io.Discard, cfg); err != nil {
				t.Fatal(err)
			}

			extracted := filepath.Join(work, "extracted")
			cmd := exec.Command(workstationtest.Tool(t, "unsquashfs"), "-no-progress", "-d", extracted, cfg.RuntimeRoot)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("extract fixture: %v\n%s", err, output)
			}
			err := runCheckRuntimeTargetFacts([]string{extracted, cfg.RuntimeRoot + ".json"})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("release check = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			facts, err := targetfacts.Read(extracted)
			if err != nil {
				t.Fatal(err)
			}
			// Installers write a later attachment only for a runtime that
			// declares it reads one.
			if declared := facts.Capabilities[targetfacts.NodeCapabilities]; !slices.Contains(declared, "extension-records-v2") {
				t.Fatalf("declared node capabilities = %q, want extension-records-v2", declared)
			}
			wantInterfaces := targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 4, ContainerdShim: []int{2, 3}, ContainerdRuntimePlugin: "io.containerd.cri.v1.runtime"}
			if !reflect.DeepEqual(facts.Interfaces, wantInterfaces) || facts.Architecture != "x86_64" ||
				!reflect.DeepEqual(facts.BaseGroups, []string{"root", "target-only"}) {
				t.Fatalf("unexpected measured properties: %+v %s %v", facts.Interfaces, facts.Architecture, facts.BaseGroups)
			}
			wantPolicy := targetfacts.Policy{
				ReservedExtensionIDs:        []string{"cdi", "cni", "containerd", "dbus-1", "extension-release.d", "firmware", "modules-load.d", "sysctl.d", "systemd", "udev"},
				ReservedHandlerNames:        tt.reserved,
				ReservedStateDirectoryNames: []string{"containerd", "etcd", "katl", "kubelet"},
				ReplaceableUnits:            []string{"systemd-timesyncd.service"},
				LegacyAcceptanceRule:        "none",
			}
			if !reflect.DeepEqual(facts.Policy, wantPolicy) {
				t.Fatalf("extension policy = %+v, want %+v", facts.Policy, wantPolicy)
			}
			wantKernel := targetfacts.Kernel{Flavour: "standard", Release: "6.12.0",
				Modules: kernelmodule.Inventory{BuiltIn: []string{"virtio_net"}, Loadable: []string{"driver_standard"}},
				Config:  map[string]string{"CONFIG_EXAMPLE": "y", "CONFIG_UNUSED": "n"}}
			if tt.flavour == "lts" {
				wantKernel.Flavour, wantKernel.Release = "lts", "6.6.50"
				wantKernel.Modules = kernelmodule.Inventory{BuiltIn: []string{"virtio_blk"}, Loadable: []string{"driver_lts"}}
				wantKernel.Config["CONFIG_EXAMPLE"] = "m"
			}
			configBytes, err := os.ReadFile(filepath.Join(extracted, targetfacts.KernelConfigPath))
			if err != nil {
				t.Fatal(err)
			}
			wantKernel.ConfigSHA256 = fmt.Sprintf("%x", sha256.Sum256(configBytes))
			if !reflect.DeepEqual(facts.Kernel, wantKernel) {
				t.Fatalf("kernel = %+v, want %+v", facts.Kernel, wantKernel)
			}
			for path, want := range (pathinventory.Inventory{
				targetfacts.RecordPath: {Type: "file"},
				"usr/lib":              {Type: "directory"},
				"lib":                  {Type: "symlink", Target: "usr/lib"},
				"etc/group":            {Type: "file"},
			}) {
				if got := facts.BasePaths[path]; got != want {
					t.Errorf("inventory[%q] = %+v, want %+v", path, got, want)
				}
			}
			if _, found := facts.BasePaths["usr/lib/sysimage/rpm/Packages"]; found {
				t.Fatal("inventory includes the excluded RPM database")
			}
		})
	}
}

func prepareRuntimeFactsFixture(t *testing.T, work, flavour string, extraHandlers ...string) (string, config) {
	t.Helper()
	root := filepath.Join(work, "runtime")
	release, builtIn, loadable, kernelConfig := "6.12.0", "virtio-net", "driver-standard.ko.zst", "y"
	if flavour == "lts" {
		release, builtIn, loadable, kernelConfig = "6.6.50", "virtio-blk", "driver-lts.ko.xz", "m"
	}
	moduleDir := "usr/lib/modules/" + release + "/"
	containerdConfig := "# base\nversion = 4 # native\n[plugins]\nversion = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.crun]\n"
	for _, handler := range extraHandlers {
		containerdConfig += "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes." + handler + "]\n"
	}
	for path, content := range map[string]string{
		"etc/containerd/config.toml":                          containerdConfig,
		"etc/group":                                           "target-only:x:121:\nroot:x:0:\n",
		"usr/bin/containerd":                                  "\x00v2.3.8\x00containerd.task.v3.Task\x00containerd.task.v2.Task\x00containerd.task.v3.Task",
		"usr/bin/containerd-shim-runc-v3":                     "",
		"usr/lib64/systemd/libsystemd-shared-262.2-3.fc45.so": "",
		"usr/lib/os-release":                                  "KATL_FLAVOUR=" + flavour + "\n",
		"usr/lib/sysimage/rpm/Packages":                       "excluded test input",
		moduleDir + "modules.builtin":                         "kernel/" + builtIn + ".ko\n",
		moduleDir + "kernel/" + loadable:                      "module",
	} {
		writeFactsFixtureFile(t, root, path, []byte(content))
	}
	writeFactsFixtureFile(t, root, "usr/lib/systemd/systemd", systemdFixture(t, "libsystemd-shared-262.2-3.fc45.so"))
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}

	data := []byte("CONFIG_EXAMPLE=" + kernelConfig + "\n# CONFIG_UNUSED is not set\n")
	var body bytes.Buffer
	archive := tar.NewWriter(&body)
	if err := archive.WriteHeader(&tar.Header{Name: "usr/src/kernels/" + release + "/.config", Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	archivePath := writeTestFile(t, work, kernelInputsFile, body.String())
	inputs := kernelInputs{
		KernelSetSHA256: strings.Repeat("a", 64), SymversSHA256: strings.Repeat("b", 64),
		Target: kernelmodule.Target{Release: release}, SHA256: fmt.Sprintf("%x", sha256.Sum256(body.Bytes())),
		ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256(data)), SizeBytes: int64(body.Len()),
	}
	if err := writeJSON(archivePath+".json", inputs, work); err != nil {
		t.Fatal(err)
	}
	cfg := config{RepoRoot: work, Flavour: flavour, Architecture: "x86_64", RuntimeRoot: filepath.Join(work, "katl-runtime-root.squashfs")}
	if err := runPrepareRuntimeTargetFacts([]string{root, "usr/lib/sysimage/rpm"}, cfg); err != nil {
		t.Fatal(err)
	}
	return root, cfg
}

func writeFactsFixtureFile(t *testing.T, root, path string, content []byte) {
	t.Helper()
	file := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func packFactsFixture(t *testing.T, root, artifact string, args ...string) {
	t.Helper()
	args = append([]string{root, artifact, "-noappend", "-no-progress", "-processors", "1"}, args...)
	cmd := exec.Command(workstationtest.Tool(t, "mksquashfs"), args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pack fixture: %v\n%s", err, output)
	}
}

func systemdFixture(t *testing.T, shared string) []byte {
	t.Helper()
	dynstr := []byte("\x00" + shared + "\x00")
	const headerSize, sectionSize, dynamicSize = 64, 64, 16
	header := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:  uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Ehsize: headerSize, Shoff: headerSize, Shentsize: sectionSize, Shnum: 3,
	}
	dynOffset := uint64(headerSize + sectionSize*int(header.Shnum))
	sections := []elf.Section64{
		{},
		{Type: uint32(elf.SHT_DYNAMIC), Off: dynOffset, Size: dynamicSize, Entsize: dynamicSize, Link: 2},
		{Type: uint32(elf.SHT_STRTAB), Off: dynOffset + dynamicSize, Size: uint64(len(dynstr))},
	}
	var image bytes.Buffer
	for _, part := range []any{header, sections, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: 1}} {
		if err := binary.Write(&image, binary.LittleEndian, part); err != nil {
			t.Fatal(err)
		}
	}
	image.Write(dynstr)
	return image.Bytes()
}
