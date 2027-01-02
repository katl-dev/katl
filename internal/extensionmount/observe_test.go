package extensionmount

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
)

const replacedUnit = "systemd-timesyncd.service"

func TestObserve(t *testing.T) {
	image := map[string]string{
		"usr/bin/chronyc":                                      "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/lib/systemd/system/chronyd.service":               "[Service]\n",
		"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n",
		"opt/katl/chrony/bin/chronyc":                          "program\n",
	}
	for k, v := range payload {
		image[k] = v
	}
	// The payload and the extension are told apart by what is recorded, so one
	// image can stand for both if each carries only what it may provide.
	chrony := map[string]string{}
	for name, content := range image {
		if strings.Contains(name, "chrony") {
			chrony[name] = content
		}
	}

	for _, test := range []struct {
		name string
		// change alters a node that activated its generation.
		change func(t *testing.T, node observedNode)
		// boot and running are a part of the one line each observation
		// reports, empty when it passes.
		boot, running string
		// unclaimed leaves the extensions without a replaces-unit claim.
		unclaimed bool
	}{
		{name: "as selected", change: func(*testing.T, observedNode) {}},
		{
			name: "another image behind the mount",
			change: func(t *testing.T, node observedNode) {
				write(t, filepath.Join(node.root, "var/lib/katl/other.raw"), "other image\n")
				attach(t, node.root, node.device(t, node.mount), "/var/lib/katl/other.raw")
			},
			boot: "is mounted from /var/lib/katl/other.raw", running: "is mounted from /var/lib/katl/other.raw",
		},
		{
			// An unchanged extension stays mounted from the generation that
			// mounted it, which retention can then remove.
			name: "mounted from a pruned copy of the payload",
			change: func(t *testing.T, node observedNode) {
				write(t, filepath.Join(node.root, "sys/devices/virtual/block", node.deviceName(t, node.mount), "loop/backing_file"), "/var/lib/katl/generations/gone/sysext/chrony.raw (deleted)\n")
			},
			boot: "is mounted from",
		},
		{
			name: "mounted through a partition of the loop device",
			change: func(t *testing.T, node observedNode) {
				number := node.device(t, node.mount)
				loop := filepath.Join(node.root, "sys/devices/virtual/block", node.deviceName(t, node.mount))
				write(t, filepath.Join(loop, "part/partition"), "1\n")
				relink(t, filepath.Join(loop, "part"), filepath.Join(node.root, "sys/dev/block", number))
			},
		},
		{
			name: "mounted through device mapper",
			change: func(t *testing.T, node observedNode) {
				number := node.device(t, node.mount)
				loop := filepath.Join(node.root, "sys/devices/virtual/block", node.deviceName(t, node.mount))
				write(t, filepath.Join(loop, "part/partition"), "1\n")
				mapper := filepath.Join(node.root, "sys/devices/virtual/block/dm-0")
				if err := os.MkdirAll(filepath.Join(mapper, "slaves"), 0o755); err != nil {
					t.Fatal(err)
				}
				relink(t, filepath.Join(loop, "part"), filepath.Join(mapper, "slaves/part"))
				relink(t, mapper, filepath.Join(node.root, "sys/dev/block", number))
			},
		},
		{
			name: "not mounted",
			change: func(t *testing.T, node observedNode) {
				node.unmount(t, node.mount)
			},
			boot: "selected but not mounted", running: "selected but not mounted",
		},
		{
			name: "writable mount",
			change: func(t *testing.T, node observedNode) {
				node.editMounts(t, func(line string) string {
					if strings.Fields(line)[4] == node.mount {
						return strings.Replace(line, " ro,", " rw,", 1)
					}
					return line
				})
			},
			boot: "is not ro", running: "is not ro",
		},
		{
			name: "mount nobody selected",
			change: func(t *testing.T, node observedNode) {
				extra := mountRoot + "/other/" + strings.Repeat("b", 64)
				node.addMount(t, extra)
				node.addMount(t, extra+"/usr")
			},
			boot: "extension other: " + mountRoot + "/other/" + strings.Repeat("b", 64) + " is mounted but not selected",
		},
		{
			// A live change that was reversed leaves the candidate mounted.
			name: "another payload of a selected extension",
			change: func(t *testing.T, node observedNode) {
				node.addMount(t, mountRoot+"/chrony/"+strings.Repeat("b", 64))
				node.addMount(t, mountRoot+"/kubernetes/"+strings.Repeat("b", 64))
			},
		},
		{
			name: "prefix link elsewhere",
			change: func(t *testing.T, node observedNode) {
				relink(t, "/tmp", filepath.Join(node.root, prefixDir, "chrony"))
			},
			boot: prefixDir + "/chrony does not link to", running: prefixDir + "/chrony does not link to",
		},
		{
			name: "prefix link nobody selected",
			change: func(t *testing.T, node observedNode) {
				relink(t, "/tmp", filepath.Join(node.root, prefixDir, "other"))
			},
			boot:    "extension other: " + prefixDir + "/other is linked but not selected",
			running: "is linked but not selected",
		},
		{
			name: "missing command",
			change: func(t *testing.T, node observedNode) {
				remove(t, filepath.Join(node.root, commandDir, "chronyc"))
			},
			boot: commandDir + "/chronyc does not link to", running: commandDir + "/chronyc does not link to",
		},
		{
			name: "command nobody selected",
			change: func(t *testing.T, node observedNode) {
				relink(t, "/opt/katl/chrony/bin/gone", filepath.Join(node.root, commandDir, "gone"))
			},
			boot:    "extension chrony: " + commandDir + "/gone is linked but not selected",
			running: "is linked but not selected",
		},
		{
			name: "another unit",
			change: func(t *testing.T, node observedNode) {
				write(t, filepath.Join(node.root, unitDir, "chronyd.service"), "[Service]\nExecStart=/bin/false\n")
			},
			boot: "chronyd.service is not the unit of the image", running: "chronyd.service is not the unit of the image",
		},
		{
			name: "unmasked base unit",
			change: func(t *testing.T, node observedNode) {
				remove(t, filepath.Join(node.root, unitDir, replacedUnit))
			},
			boot: "is not masked", running: "is not masked",
		},
		{
			name:      "mask nobody claimed",
			unclaimed: true,
			change: func(t *testing.T, node observedNode) {
				relink(t, "/dev/null", filepath.Join(node.root, unitDir, replacedUnit))
			},
			boot: "is masked but no selected extension replaces it", running: "is masked but no selected extension replaces it",
		},
		{
			name: "another Kubernetes payload",
			change: func(t *testing.T, node observedNode) {
				node.unmount(t, kubernetesrelease.MountedPayload)
				node.addMount(t, kubernetesrelease.MountedPayload)
			},
			boot:    "does not hold the selected payload",
			running: "does not hold the selected payload",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			claims := []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: replacedUnit}}
			if test.unclaimed {
				claims = nil
			}
			refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind, "kubernetes": "katl.system-extension.v1"}, claims...)
			commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, images: map[string]map[string]string{
				refs["chrony"].SHA256: chrony, refs["kubernetes"].SHA256: payload,
			}}
			if err := Activate(t.Context(), root, generationID, commands); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}
			node := observedNode{root: root, mount: mountRoot + "/chrony/" + refs["chrony"].SHA256}

			test.change(t, node)

			for _, observe := range []struct {
				name string
				run  func(context.Context, string, string, generation.MergeRunner) (generation.MergeObservation, error)
				want string
			}{
				{name: "Observe", run: Observe, want: test.boot},
				{name: "ObserveRunning", run: ObserveRunning, want: test.running},
			} {
				observation, err := observe.run(t.Context(), root, generationID, nothingMerged)
				if err != nil {
					t.Fatalf("%s() error = %v", observe.name, err)
				}
				failures := observation.Failures()
				if observe.want == "" {
					if len(failures) != 0 || !observation.Passed("sysext", "chrony") || !observation.Passed("sysext", "kubernetes") {
						t.Errorf("%s() failures = %q, want both extensions passed", observe.name, failures)
					}
					continue
				}
				if len(failures) != 1 || !strings.Contains(failures[0], observe.want) {
					t.Errorf("%s() failures = %q, want one containing %q", observe.name, failures, observe.want)
				}
			}
		})
	}
}

func nothingMerged(_ context.Context, argv []string) ([]byte, error) {
	if argv[1] == "status" {
		return []byte(`[{"hierarchy":"/usr","extensions":[]}]`), nil
	}
	return []byte(`[]`), nil
}

type observedNode struct{ root, mount string }

func (n observedNode) device(t *testing.T, mount string) string {
	t.Helper()
	info, mounted, err := readMount(n.root, mount)
	if err != nil || !mounted {
		t.Fatalf("readMount(%s) = %t, %v", mount, mounted, err)
	}
	number, _, _ := strings.Cut(info.source, " ")
	return number
}

func (n observedNode) deviceName(t *testing.T, mount string) string {
	t.Helper()
	return "loop" + strings.TrimPrefix(n.device(t, mount), "7:")
}

func (n observedNode) editMounts(t *testing.T, edit func(string) string) {
	t.Helper()
	path := filepath.Join(n.root, "proc/self/mountinfo")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := slices.Collect(strings.Lines(string(data)))
	for i, line := range lines {
		lines[i] = edit(line)
	}
	write(t, path, strings.Join(lines, ""))
}

func (n observedNode) unmount(t *testing.T, mount string) {
	t.Helper()
	n.editMounts(t, func(line string) string {
		if strings.Fields(line)[4] == mount {
			return ""
		}
		return line
	})
}

func (n observedNode) addMount(t *testing.T, mount string) {
	t.Helper()
	path := filepath.Join(n.root, "proc/self/mountinfo")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(data)+"91 1 7:99 / "+mount+" ro,nosuid,nodev - erofs /dev/loop99 ro\n")
}

func relink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}
