package systemextensionbundle

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/systemdunit"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
)

// criRuntimePlugin is the plugin that the base containerd configuration
// defines its runtime handlers under, and baseHandlers are the names of those
// handlers, which the target facts reserve beside the compiled-in ones.
var criRuntimePlugin, baseHandlers = func() (string, []string) {
	plugin, handlers, err := targetfacts.ContainerdBaseRuntimes(os.DirFS("../../../mkosi.profiles/runtime/mkosi.extra"))
	if err != nil || plugin == "" || len(handlers) == 0 {
		panic(fmt.Sprintf("base containerd runtimes %q %v: %v", plugin, handlers, err))
	}
	return plugin, handlers
}()

const (
	inspectSysextRelease  = "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
	inspectConfextRelease = "ID=katlos\nCONFEXT_LEVEL=1\nCONFEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"
	inspectSysextPath     = "/usr/lib/extension-release.d/extension-release.demo"
	inspectConfextPath    = "/etc/extension-release.d/extension-release.demo-conf"
)

// runtimeDropIn renders a version 3 handler table where containerd reads it.
func runtimeDropIn(handler, fields string) string {
	return "version=3\n[plugins.'" + criRuntimePlugin + "'.containerd.runtimes." + handler + "]\n" + fields
}

func TestConfextOrderMatchesSystemd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd comparator is available on Linux")
	}
	analyze := workstationtest.Tool(t, "systemd-analyze")
	generated := generation.GeneratedConfextName
	for _, id := range []string{"a", "a9", "a--", "bird2", "gvisor", "net10", "z", "zzz", "zzz-9", "zzz9", "zzzy9"} {
		if err := ValidateID(id); err != nil {
			t.Fatalf("invalid corpus ID %q: %v", id, err)
		}
		name := id + "-conf"
		if out, err := exec.CommandContext(t.Context(), analyze, "compare-versions", name, "lt", generated).CombinedOutput(); err != nil {
			t.Fatalf("systemd order for %q: %v %s", name, err, out)
		}
		if systemdunit.CompareVersions(name, generated) >= 0 {
			t.Errorf("%q must sort before %q", name, generated)
		}
	}
	for _, pair := range []struct {
		name, operator string
	}{
		{"zzzz-a", "lt"},
		{"9tools", "gt"},
		{"zzzz_katl_node", "gt"},
	} {
		if out, err := exec.CommandContext(t.Context(), analyze, "compare-versions", pair.name, pair.operator, generated).CombinedOutput(); err != nil {
			t.Fatalf("systemd order for %q: %v %s", pair.name, err, out)
		}
		got := systemdunit.CompareVersions(pair.name, generated)
		if (got < 0) != (pair.operator == "lt") || got == 0 {
			t.Errorf("comparison disagrees with systemd for %q: %d", pair.name, got)
		}
	}
}

// declaredBundle returns a bundle that declares everything its images provide,
// and target facts that admit it.
func declaredBundle(t *testing.T) (Bundle, map[string]io.ReaderAt, targetfacts.Facts) {
	t.Helper()
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/usr/bin/demo", content: "#!/unavailable/must-never-run\n"},
		{name: "/usr/lib/demo/defaults/current", link: "../value"},
		{name: "/usr/lib/demo/value", content: "value"},
		{name: "/usr/share/licenses/demo/COPYING", content: "license"},
		{name: "/opt/demo/assets/logo", content: "logo"},
		{name: "/usr/libexec/cni/demo", content: "plugin"},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\nUser=demo\nStateDirectory=demo\n"},
		{name: "/usr/lib/systemd/system/demo.service.d/10-cache.conf", content: "[Service]\nDynamicUser=yes\nCacheDirectory=demo-cache\nSupplementaryGroups=netdev\n"},
	})
	confext := inspectionImage(t, []tarEntry{
		{name: inspectConfextPath, content: inspectConfextRelease},
		{name: "/etc/demo/config", content: "settings"},
		{name: "/etc/containerd/conf.d/50-demo.toml", content: runtimeDropIn("runsc", "runtime_type='io.containerd.runsc.v1'") + "\n[plugins.'" + criRuntimePlugin + "'.containerd.runtimes.runsc.options]\nTypeUrl='x'\n"},
	})
	bundle, readers := inspectionBundle(sysext, confext, "cni.plugin", "containerd.runtime", "core", "systemd.units")
	config := extensionfacts.Requirement{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3"]`)}
	bundle.Requires = slices.Insert(bundle.Requires, 1, config)
	bundle.Claims = []extensionfacts.Claim{{Kind: "cache-directory", Name: "demo-cache"}, {Kind: "containerd.runtime", Name: "runsc"}, {Kind: "state-directory", Name: "demo"}}

	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{ContainerdConfig: 3, ContainerdRuntimePlugin: criRuntimePlugin}, BaseGroups: []string{"netdev"}}
	facts.Policy.ReservedHandlerNames = baseHandlers
	return bundle, readers, facts
}

func TestInspectClassesAndClaims(t *testing.T) {
	bundle, readers, facts := declaredBundle(t)
	result, err := Inspect(bundle, readers, facts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Requires, bundle.Requires) || !slices.Equal(result.Claims, bundle.Claims) {
		t.Errorf("unexpected inspection: %+v", result)
	}

	bundle.Requires = []extensionfacts.Requirement{bundle.Requires[0], {Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3","4"]`)}}
	bundle.Claims = nil
	_, err = Inspect(bundle, readers, facts, nil)
	expectInspection(t, err, "manifest understates requirements", "manifest understates claims", "provided \"core\"", "provided \"systemd.units\"", "provided \"cni.plugin\"", "provided \"containerd.runtime\"", "containerd.config exact 3", "state-directory/demo")
}

// Only facts that the target does not carry are reported as missing. A target
// that lists base groups judges a group, and refuses an unknown one outright.
func TestInspectReportsMissingTargetFacts(t *testing.T) {
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\nGroup=unknown\n"},
	})
	bundle, readers := inspectionBundle(sysext, nil, "core", "systemd.units")
	for _, test := range []struct {
		name           string
		groups, wanted []string
	}{
		{name: "no base groups", wanted: []string{"base groups"}},
		{name: "group outside the listed ones", groups: []string{"netdev"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), BaseGroups: test.groups}

			_, err := Inspect(bundle, readers, facts, nil)

			expectInspection(t, err, "Group=unknown is not provided by the target")
			var missing *TargetFactsError
			var got []string
			if errors.As(err, &missing) {
				got = missing.Missing
			}
			if !slices.Equal(got, test.wanted) {
				t.Errorf("missing target facts = %q, want %q", got, test.wanted)
			}
		})
	}
}

func TestInspectHostileLayout(t *testing.T) {
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: strings.ReplaceAll(inspectSysextRelease, "ID=katlos", "ID=_any")},
		{name: "/etc/demo/wrong-image", content: "wrong"},
		{name: "/usr/bin/nested/exec", content: "wrong"},
		{name: "/usr/lib/systemd/system/kubelet.service", content: "wrong"},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\nUser=unknown\nSupplementaryGroups=unknown\nConfigurationDirectory=demo\nStateDirectory=kubelet\n"},
		{name: "/usr/lib/systemd/system/other.service.d/10.conf", content: "wrong"},
		{name: "/usr/lib/modules/fake.ko", content: "wrong"},
		{name: "/usr/lib/extension-release.d/extension-release.other", content: "wrong"},
		{name: "/usr/lib/demo/whiteout", kind: tar.TypeChar},
		{name: "/usr/lib/demo/fifo", kind: tar.TypeFifo},
		{name: "/usr/lib/demo/special", mode: 0o6755, content: "wrong"},
		{name: "/usr/lib/demo/opaque", content: "wrong", xattrs: map[string]string{"trusted.overlay.opaque": "y", "user.overlay.origin": "other"}},
		{name: "/usr/lib/demo/abs", link: "/usr/lib/demo/special"},
		{name: "/usr/lib/demo/escape", link: "x/.."},
		{name: "/usr/lib/demo/x", link: "."},
		{name: "/usr/lib/demo/loop", link: "loop"},
	})
	cases := []tarEntry{
		{name: inspectConfextPath, content: strings.ReplaceAll(inspectConfextRelease, "CONFEXT_LEVEL=1", "CONFEXT_LEVEL=2")},
		{name: "/usr/share/demo/wrong-image", content: "wrong"},
		{name: "/etc/extension-release.d/extension-release.other-conf", content: "wrong"},
	}
	for _, name := range []string{
		"/etc/katl/node.json", "/etc/kubernetes/kubelet", "/etc/pam.d/demo", "/etc/security/demo",
		"/etc/ssh/authorized_keys/demo", "/etc/ssh/sshd_config.d/demo", "/etc/sudoers.d/demo", "/etc/sysusers.d/demo",
		"/etc/fstab", "/etc/group", "/etc/gshadow", "/etc/hostname", "/etc/passwd", "/etc/shadow",
		"/etc/ssh/sshd_config", "/etc/subgid", "/etc/subuid", "/etc/sudoers", "/etc/systemd/system/kubelet.service",
	} {
		cases = append(cases, tarEntry{name: name, content: "wrong"})
	}
	confext := inspectionImage(t, cases)
	bundle, readers := inspectionBundle(sysext, confext, "core")
	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), BasePaths: pathinventory.Inventory{
		"etc/demo": {Type: "directory"}, "usr/lib/demo": {Type: "symlink"},
		"usr/share/demo": {Type: "directory"}, "opt/demo": {Type: "directory"},
	}}
	_, err := Inspect(bundle, readers, facts, nil)
	expectInspection(t, err,
		`extension id at "/etc/demo"`, `extension id at "/usr/lib/demo"`, `extension id at "/usr/share/demo"`, `extension id at "/opt/demo"`,
		`ID must be "katlos"`, `CONFEXT_LEVEL must be "1"`, "image class at \"/etc/demo/wrong-image\"",
		"image class at \"/usr/share/demo/wrong-image\"", "closed layout at \"/usr/bin/nested/exec\"",
		"systemd.units layout at \"/usr/lib/systemd/system/kubelet.service\"", "10.conf",
		"protected sysext path at \"/usr/lib/modules/fake.ko\"", "extension-release.other",
		"whiteout", "fifo", "setuid and setgid", "trusted.overlay.opaque", "user.overlay.origin", "/abs", "/escape", "/loop",
		"User=unknown", "SupplementaryGroups=unknown", "immutable /etc", "state-directory/kubelet is reserved")
	for _, entry := range cases[2:] {
		expectInspection(t, err, `protected /etc path at "`+entry.name+`"`)
	}
}

func TestInspectReservedIntegrationNames(t *testing.T) {
	for _, id := range []string{"9tools", "katl-demo", "zzzz-a", "demo-conf"} {
		if err := ValidateID(id); err == nil {
			t.Errorf("accepted invalid id %q", id)
		}
	}
	confext := inspectionImage(t, []tarEntry{
		{name: inspectConfextPath, content: inspectConfextRelease},
		{name: "/etc/containerd/conf.d/50-containerd.toml", content: runtimeDropIn("crun", "")},
		{name: "/etc/containerd/hidden.conf", content: "wrong"},
	})
	bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), confext, "core")
	bundle.Name = "containerd"
	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{ContainerdConfig: 4, ContainerdRuntimePlugin: criRuntimePlugin}}
	facts.Policy.ReservedHandlerNames = baseHandlers
	_, err := Inspect(bundle, readers, facts, nil)
	expectInspection(t, err, "reserved integration name", "containerd.runtime", "reserved claim", "configuration version", "hidden.conf")

	bundle, readers = inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), nil, "core")
	bundle.Name = "firmware"
	_, err = Inspect(bundle, readers, facts, nil)
	expectInspection(t, err, `"firmware" is a reserved integration name`)
}

// Every handler the target's base configuration defines is reserved, not only
// those of the shipped configuration.
func TestInspectRefusesBaseHandler(t *testing.T) {
	base := fstest.MapFS{"etc/containerd/config.toml": {Data: []byte(`version = 3
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.crun]
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kata]
`)}}
	plugin, handlers, err := targetfacts.ContainerdBaseRuntimes(base)
	if err != nil {
		t.Fatal(err)
	}
	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{ContainerdConfig: 3, ContainerdRuntimePlugin: plugin}}
	facts.Policy.ReservedHandlerNames = handlers
	inspect := func(handler string) error {
		confext := inspectionImage(t, []tarEntry{
			{name: inspectConfextPath, content: inspectConfextRelease},
			{name: "/etc/containerd/conf.d/50-demo.toml", content: runtimeDropIn(handler, "")},
		})
		bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), confext, "containerd.runtime", "core")
		bundle.Requires = append(bundle.Requires, extensionfacts.Requirement{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3"]`)})
		bundle.Claims = []extensionfacts.Claim{{Kind: "containerd.runtime", Name: handler}}
		_, err := Inspect(bundle, readers, facts, nil)
		return err
	}

	refused, admitted := inspect("kata"), inspect("runsc")

	expectInspection(t, refused, "reserved claim", "containerd.runtime/kata")
	if admitted != nil {
		t.Errorf("handler the base does not define was refused: %v", admitted)
	}
}

func TestInspectDeferredPathClass(t *testing.T) {
	bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/usr/lib/firmware/demo/blob", content: "firmware"},
	}), nil, "core")
	result, err := Inspect(bundle, readers, targetfacts.Facts{}, nil)
	expectInspection(t, err, "manifest understates requirements", "firmware")
	if err := Evaluate(result.Requires, Facts{ABIVersions: []string{ABI}, PathClasses: []string{"core"}}); err == nil || !strings.Contains(err.Error(), "firmware") {
		t.Fatalf("target admitted a deferred path class: %v", err)
	}
}

type tarEntry struct {
	name, content, link string
	kind                byte
	mode                int64
	xattrs              map[string]string
}

func inspectionImage(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var input bytes.Buffer
	writer := tar.NewWriter(&input)
	dirs := make(map[string]bool)
	var writeDir func(string)
	writeDir = func(name string) {
		if name == "/" || dirs[name] {
			return
		}
		writeDir(path.Dir(name))
		dirs[name] = true
		if err := writer.WriteHeader(&tar.Header{Name: strings.TrimPrefix(name, "/"), Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range entries {
		writeDir(path.Dir(entry.name))
		kind, mode := entry.kind, entry.mode
		if mode == 0 {
			mode = 0o644
		}
		if entry.link != "" {
			kind = tar.TypeSymlink
		}
		header := &tar.Header{Name: strings.TrimPrefix(entry.name, "/"), Typeflag: kind, Mode: mode, Size: int64(len(entry.content)), Linkname: entry.link, PAXRecords: map[string]string{}}
		for key, value := range entry.xattrs {
			header.PAXRecords["SCHILY.xattr."+key] = value
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, entry.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(t.TempDir(), "inspection.raw")
	cmd := exec.CommandContext(t.Context(), workstationtest.Tool(t, "mkfs.erofs"), "--quiet", "-b4096", "-T0", "--all-time", "-Uclear", "--all-root", "--tar=f", image)
	cmd.Stdin = &input
	cmd.Env = append(cmd.Environ(), "SOURCE_DATE_EPOCH=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build image fixture: %v\n%s", err, out)
	}
	data, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func inspectionBundle(sysext, confext []byte, classes ...string) (Bundle, map[string]io.ReaderAt) {
	bundle := Bundle{
		ArtifactKind: ABIArtifactKind, Name: "demo", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Requires:                   []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}},
		Payloads:                   []Descriptor{{Role: SysextRole, FileName: "demo.raw", SizeBytes: int64(len(sysext))}},
	}
	readers := map[string]io.ReaderAt{"demo.raw": bytes.NewReader(sysext)}
	if confext != nil {
		bundle.Payloads = append(bundle.Payloads, Descriptor{Role: ConfextRole, FileName: "demo-conf.raw", SizeBytes: int64(len(confext))})
		readers["demo-conf.raw"] = bytes.NewReader(confext)
	}
	for _, class := range classes {
		bundle.Requires = append(bundle.Requires, extensionfacts.Requirement{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"` + class + `"`)})
	}
	return bundle, readers
}

func expectInspection(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("inspection unexpectedly succeeded")
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("inspection did not report %q:\n%v", part, err)
		}
	}
}

// systemd ends a line at a lone carriage return, so a directive that follows
// one is in effect even when the text before it looks like a comment.
func TestInspectLoneCarriageReturn(t *testing.T) {
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: "#x\rID=_any\n" + inspectSysextRelease},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\n#x\rStateDirectory=kubelet\n#y\rUser=root\n#z\rConfigurationDirectory=demo\n"},
	})
	bundle, readers := inspectionBundle(sysext, nil, "core", "systemd.units")
	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()}

	_, err := Inspect(bundle, readers, facts, nil)

	expectInspection(t, err, "state-directory/kubelet is reserved", "User=root", "immutable /etc", `release record at "`+inspectSysextPath+`"`)
}

func TestInspectContainerdHandlerShape(t *testing.T) {
	table := "plugins.'" + criRuntimePlugin + "'.containerd.runtimes.<name>"
	for _, test := range []struct {
		name, config string
		plugin       string
		want         []string
	}{
		{"top-level runtimes", "version=3\n[runtimes.runsc]\nruntime_type='io.containerd.runsc.v1'\n", criRuntimePlugin, []string{"containerd.runtime", table}},
		{"another plugin", "version=3\n[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.runsc]\n", criRuntimePlugin, []string{table}},
		{"base handler", runtimeDropIn("crun", ""), criRuntimePlugin, []string{"reserved claim", "containerd.runtime/crun"}},
		{"compiled-in handler", runtimeDropIn("runc", ""), criRuntimePlugin, []string{"reserved claim", "containerd.runtime/runc is reserved by the target. Use an unused name"}},
		{"target without a plugin", runtimeDropIn("runsc", ""), "", []string{"no CRI runtime plugin"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			confext := inspectionImage(t, []tarEntry{
				{name: inspectConfextPath, content: inspectConfextRelease},
				{name: "/etc/containerd/conf.d/50-demo.toml", content: test.config},
			})
			bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), confext, "core")
			facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{ContainerdConfig: 3, ContainerdRuntimePlugin: test.plugin}}
			facts.Policy.ReservedHandlerNames = append(facts.Policy.ReservedHandlerNames, baseHandlers...)

			_, err := Inspect(bundle, readers, facts, nil)

			expectInspection(t, err, test.want...)
		})
	}
}

func TestInspectRecord(t *testing.T) {
	bundle, readers, facts := declaredBundle(t)

	record, err := Inspect(bundle, readers, facts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if record.ArtifactKind != ABIArtifactKind {
		t.Errorf("artifact kind = %q, want %q", record.ArtifactKind, ABIArtifactKind)
	}
	images := make(map[string]extensionfacts.Image)
	for _, image := range record.Images {
		images[image.FileName] = image
	}
	if got := images["demo.raw"].ReleaseRecord["ARCHITECTURE"]; got != "x86-64" {
		t.Errorf("sysext release record ARCHITECTURE = %q", got)
	}
	if got := images["demo-conf.raw"].ReleaseRecord["CONFEXT_LEVEL"]; got != "1" {
		t.Errorf("confext release record CONFEXT_LEVEL = %q", got)
	}
	if len(images) != 2 || images["demo.raw"].Class != "sysext" || images["demo-conf.raw"].Class != "confext" {
		t.Fatalf("images = %+v, want demo.raw as sysext and demo-conf.raw as confext", record.Images)
	}
	for name, want := range map[string]pathinventory.Entry{
		"usr":                           {Type: "directory"},
		"usr/bin/demo":                  {Type: "file"},
		"usr/lib/demo/defaults/current": {Type: "symlink", Target: "../value"},
	} {
		if got := images["demo.raw"].Paths[name]; got != want {
			t.Errorf("sysext inventory[%q] = %+v, want %+v", name, got, want)
		}
	}
	if got := images["demo-conf.raw"].Paths["etc/containerd/conf.d/50-demo.toml"]; got.Type != "file" {
		t.Errorf("confext inventory lacks the containerd drop-in: %+v", got)
	}
	if _, rooted := images["demo.raw"].Paths["/usr"]; rooted {
		t.Error("inventory paths must be relative to the image root")
	}

	// Digests are of the exact bytes the images carry, computed here from the
	// literals the fixtures were built from.
	hashOf := func(content string) string { sum := sha256.Sum256([]byte(content)); return hex.EncodeToString(sum[:]) }
	wantHooked := []extensionfacts.HookedFile{
		{Path: "etc/containerd/conf.d/50-demo.toml", SHA256: hashOf(runtimeDropIn("runsc", "runtime_type='io.containerd.runsc.v1'") + "\n[plugins.'" + criRuntimePlugin + "'.containerd.runtimes.runsc.options]\nTypeUrl='x'\n")},
		{Path: "usr/lib/systemd/system/demo.service", SHA256: hashOf("[Service]\nUser=demo\nStateDirectory=demo\n")},
		{Path: "usr/lib/systemd/system/demo.service.d/10-cache.conf", SHA256: hashOf("[Service]\nDynamicUser=yes\nCacheDirectory=demo-cache\nSupplementaryGroups=netdev\n")},
	}
	if !slices.Equal(record.HookedFiles, wantHooked) {
		t.Errorf("hooked files = %+v, want %+v", record.HookedFiles, wantHooked)
	}
}

// No image implies a systemd floor or a shim version, so only the declaration
// carries them to the decisions that reuse the record.
func TestInspectRecordDeclaredRequirements(t *testing.T) {
	bundle, readers, facts := declaredBundle(t)
	systemd := extensionfacts.Requirement{Kind: "interface", Name: "systemd", Comparison: "floor", Operand: json.RawMessage(`"262"`)}
	shim := extensionfacts.Requirement{Kind: "interface", Name: "containerd.shim", Comparison: "any-of", Operand: json.RawMessage(`["3"]`)}
	canonical := slices.Insert(slices.Clone(bundle.Requires), 2, shim, systemd)
	bundle.Requires = slices.Clone(canonical)
	slices.Reverse(bundle.Requires)
	declared := slices.Clone(bundle.Requires)

	record, err := Inspect(bundle, readers, facts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(record.Requires, canonical) {
		t.Errorf("requirements = %+v, want %+v", record.Requires, canonical)
	}
	if !reflect.DeepEqual(bundle.Requires, declared) {
		t.Errorf("inspection changed the bundle's requirements: %+v", bundle.Requires)
	}
}

func TestInspectRecordIgnoresTarget(t *testing.T) {
	bundle, readers, facts := declaredBundle(t)
	other := facts
	other.BaseGroups = []string{"netdev", "wheel"}
	other.BasePaths = pathinventory.Inventory{"usr/lib/unrelated": {Type: "file"}}
	other.Policy = targetfacts.ExtensionPolicy()
	other.Policy.ReservedHandlerNames = append(slices.Clone(facts.Policy.ReservedHandlerNames), "unrelated")
	other.Policy.ReservedStateDirectoryNames = append(slices.Clone(other.Policy.ReservedStateDirectoryNames), "unrelated")

	first, err := Inspect(bundle, readers, facts, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Inspect(bundle, readers, other, nil)
	if err != nil {
		t.Fatal(err)
	}

	firstBytes, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	secondBytes, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatalf("record depends on the target:\n%s\n%s", firstBytes, secondBytes)
	}
}
