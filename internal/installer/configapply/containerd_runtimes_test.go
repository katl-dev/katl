package configapply

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const runtimePlugin = "io.containerd.cri.v1.runtime"

func runscDropIn(body string) []byte {
	return []byte("version = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]\n" + body)
}

// The merge cases state what `containerd config dump` reports for the same
// files on containerd 2.3.
func TestContainerdRuntimesMergeAsContainerdDoes(t *testing.T) {
	const extension = `extension "gvisor"`
	shipped := ContainerdDropIn{
		Path: "/etc/containerd/conf.d/50-gvisor.toml", Source: extension, Extension: true,
		Content: runscDropIn(`runtime_type = "io.containerd.runsc.v1"
pod_annotations = ["a", "b"]
privileged_without_host_devices = true
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc.options]
TypeUrl = "io.containerd.runsc.v1.options"
BinaryName = "/usr/bin/runsc"
`),
	}
	operator := func(name, body string) ContainerdDropIn {
		return ContainerdDropIn{Path: "/etc/containerd/conf.d/" + name, Source: "host configuration", Content: runscDropIn(body)}
	}
	set := func(field, value, source, by string) RuntimeField {
		return RuntimeField{Handler: "runsc", Field: field, Value: value, Source: source, OverriddenBy: by}
	}
	untouched := []RuntimeField{
		set("options.BinaryName", `"/usr/bin/runsc"`, extension, ""),
		set("options.TypeUrl", `"io.containerd.runsc.v1.options"`, extension, ""),
		set("pod_annotations", `["a","b"]`, extension, ""),
		set("privileged_without_host_devices", `true`, extension, ""),
		set("runtime_type", `"io.containerd.runsc.v1"`, extension, ""),
	}
	replaced := shipped
	replaced.Replaced = true

	for name, tc := range map[string]struct {
		files []ContainerdDropIn
		want  []RuntimeField
	}{
		"extension alone, other operator handlers are not reported": {
			files: []ContainerdDropIn{shipped, {
				Path: "/etc/containerd/conf.d/60-crun.toml", Source: "host configuration",
				Content: []byte("version = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.youki]\nruntime_type = \"io.containerd.runc.v2\"\n"),
			}},
			want: untouched,
		},
		// An operator file does not win by being the operator's: file names order.
		"file names decide, and false and an empty array override": {
			files: []ContainerdDropIn{
				operator("90-x.toml", "privileged_without_host_devices = false\npod_annotations = []\n"),
				shipped,
				operator("40-x.toml", "runtime_type = \"io.containerd.other.v1\"\n"),
			},
			want: []RuntimeField{
				untouched[0],
				untouched[1],
				set("pod_annotations", `["a","b"]`, extension, "host configuration 90-x.toml"),
				set("pod_annotations", `[]`, "host configuration", ""),
				set("privileged_without_host_devices", `true`, extension, "host configuration 90-x.toml"),
				set("privileged_without_host_devices", `false`, "host configuration", ""),
				set("runtime_type", `"io.containerd.other.v1"`, "host configuration", extension+" 50-gvisor.toml"),
				untouched[4],
			},
		},
		"one option leaves the rest of the table": {
			files: []ContainerdDropIn{shipped, operator("90-x.toml", "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc.options]\nBinaryName = \"/opt/runsc\"\n")},
			want: slices.Concat([]RuntimeField{
				set("options.BinaryName", `"/usr/bin/runsc"`, extension, "host configuration 90-x.toml"),
				set("options.BinaryName", `"/opt/runsc"`, "host configuration", ""),
			}, untouched[1:]),
		},
		"a value replaces the table": {
			files: []ContainerdDropIn{shipped, operator("90-x.toml", "options = \"none\"\n")},
			want: []RuntimeField{
				set("options", `"none"`, "host configuration", ""),
				set("options.BinaryName", `"/usr/bin/runsc"`, extension, "host configuration 90-x.toml"),
				set("options.TypeUrl", `"io.containerd.runsc.v1.options"`, extension, "host configuration 90-x.toml"),
				untouched[2], untouched[3], untouched[4],
			},
		},
		"a file at the extension's path replaces it": {
			files: []ContainerdDropIn{replaced, operator("50-gvisor.toml", "runtime_type = \"io.containerd.other.v1\"\n")},
			want:  []RuntimeField{set("runtime_type", `"io.containerd.other.v1"`, "host configuration", "")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ContainerdRuntimes(runtimePlugin, tc.files)
			if err != nil {
				t.Fatalf("ContainerdRuntimes() error = %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("ContainerdRuntimes() = %#v\nwant %#v", got, tc.want)
			}
		})
	}
}

// A plan reads the extension's drop-in from the record the node keeps, and
// applies path precedence before the merge.
func TestPlanReportsHandlersFromRecords(t *testing.T) {
	const dropIn = "etc/containerd/conf.d/50-driver.toml"
	content := string(runscDropIn("runtime_type = \"io.containerd.other.v1\"\n"))
	shipped := runscDropIn("runtime_type = \"io.containerd.runsc.v1\"\n")
	digest := sha256.Sum256(shipped)
	for name, tc := range map[string]struct {
		path string
		want []RuntimeField
	}{
		"operator file after the extension's": {
			path: "/etc/containerd/conf.d/90-x.toml",
			want: []RuntimeField{
				{Handler: "runsc", Field: "runtime_type", Value: `"io.containerd.runsc.v1"`, Source: `extension "registry.example/driver"`, OverriddenBy: "host configuration 90-x.toml"},
				{Handler: "runsc", Field: "runtime_type", Value: `"io.containerd.other.v1"`, Source: "host configuration"},
			},
		},
		"operator file at the extension's path": {
			path: "/" + dropIn,
			want: []RuntimeField{{Handler: "runsc", Field: "runtime_type", Value: `"io.containerd.other.v1"`, Source: "host configuration"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := keptRecordPaths(t, extensionfacts.Record{
				ArtifactKind: systemextensionbundle.ABIArtifactKind,
				Images:       []extensionfacts.Image{driverImage(extensionrecord.Confext, dropIn)},
				HookedFiles:  []extensionfacts.HookedFile{{Path: dropIn, SHA256: hex.EncodeToString(digest[:]), Content: shipped}},
			}, "none")
			request.TargetFacts = func() (targetfacts.Facts, error) {
				return targetfacts.Facts{
					Policy:     targetfacts.ExtensionPolicy(),
					Interfaces: targetfacts.Interfaces{ContainerdConfig: 3, ContainerdRuntimePlugin: runtimePlugin},
				}, nil
			}
			request.ClusterDefaults = NodeOverlay{HostConfiguration: hostConfigurationPointer(testHostConfiguration("containerd", tc.path, content))}

			planned, err := PlanTrustedBundle(request)
			if err != nil {
				t.Fatalf("PlanTrustedBundle() error = %v", err)
			}

			got := planned.Plan.Decision.ContainerdRuntimes
			if !slices.Equal(got, tc.want) {
				t.Errorf("plan handlers = %#v\nwant %#v", got, tc.want)
			}
		})
	}
}
