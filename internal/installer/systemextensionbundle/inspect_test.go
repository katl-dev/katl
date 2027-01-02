package systemextensionbundle

import (
	"archive/tar"
	"bytes"
	"cmp"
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
		{name: "/opt/katl/demo/bin/demo", content: "#!/unavailable/must-never-run\n", mode: 0o755},
		{name: "/opt/katl/demo/bin/alias", link: "demo"},
		{name: "/opt/katl/demo/defaults/current", link: "../value"},
		{name: "/opt/katl/demo/value", content: "value"},
		{name: "/opt/katl/demo/licenses/COPYING", content: "license"},
		{name: "/usr/bin/demo", link: "../../opt/katl/demo/bin/demo"},
		{name: "/usr/bin/demo-alias", link: "./../../opt/katl/./demo/bin/alias"},
		{name: "/usr/bin/containerd-shim-runsc-v1", link: "../../opt/katl/demo/bin/demo"},
		{name: "/usr/libexec/cni/demo", link: "../../../opt/katl/demo/bin/demo"},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\nExecStart=/opt/katl/demo/bin/demo demo\nUser=demo\nStateDirectory=demo\n"},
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
	result, err := Inspect(bundle, readers, facts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Requires, bundle.Requires) || !slices.Equal(result.Claims, bundle.Claims) {
		t.Errorf("unexpected inspection: %+v", result)
	}

	bundle.Requires = []extensionfacts.Requirement{bundle.Requires[0], {Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3","4"]`)}}
	bundle.Claims = nil
	_, err = Inspect(bundle, readers, facts)
	expectInspection(t, err, "manifest understates requirements", "manifest understates claims", "provided \"core\"", "provided \"systemd.units\"", "provided \"cni.plugin\"", "provided \"containerd.runtime\"", "containerd.config exact 3", "state-directory/demo")
}

// Only facts that the target does not carry are reported as missing. A target
// that lists base groups, even none, judges a group and refuses an unknown one
// outright.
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
		{name: "empty base group list", groups: []string{}},
		{name: "group outside the listed ones", groups: []string{"netdev"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), BaseGroups: test.groups}

			_, err := Inspect(bundle, readers, facts)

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
		{name: "/usr/lib/demo/private", content: "wrong"},
		{name: "/usr/share/licenses/demo/COPYING", content: "wrong"},
		{name: "/opt/demo/private", content: "wrong"},
		{name: "/opt/katl/other/private", content: "wrong"},
		{name: "/opt/katl/demo/whiteout", kind: tar.TypeChar},
		{name: "/opt/katl/demo/fifo", kind: tar.TypeFifo},
		{name: "/opt/katl/demo/special", mode: 0o6755, content: "wrong"},
		{name: "/opt/katl/demo/opaque", content: "wrong", xattrs: map[string]string{"trusted.overlay.opaque": "y", "user.overlay.origin": "other"}},
		{name: "/opt/katl/demo/abs", link: "/opt/katl/demo/special"},
		{name: "/opt/katl/demo/escape", link: "x/.."},
		{name: "/opt/katl/demo/x", link: "."},
		{name: "/opt/katl/demo/loop", link: "loop"},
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
		"etc/demo": {Type: "directory"}, "opt/katl/demo": {Type: "symlink"},
		"usr/lib/demo": {Type: "directory"}, "opt/demo": {Type: "directory"},
	}}
	_, err := Inspect(bundle, readers, facts)
	expectInspection(t, err,
		`extension id at "/etc/demo"`, `extension id at "/opt/katl/demo"`,
		`closed layout at "/usr/lib/demo/private"`, `closed layout at "/usr/share/licenses/demo/COPYING"`,
		`closed layout at "/opt/demo/private"`, `closed layout at "/opt/katl/other/private"`,
		`Move private content under "/opt/katl/demo"`,
		`ID must be "katlos"`, `CONFEXT_LEVEL must be "1"`, "image class at \"/etc/demo/wrong-image\"",
		"image class at \"/usr/share/demo/wrong-image\"", "named entry at \"/usr/bin/nested/exec\"",
		"systemd.units layout at \"/usr/lib/systemd/system/kubelet.service\"", "10.conf",
		"protected sysext path at \"/usr/lib/modules/fake.ko\"", "extension-release.other",
		"whiteout", "fifo", "setuid and setgid", "trusted.overlay.opaque", "user.overlay.origin", "/abs", "/escape", "/loop",
		"User=unknown", "SupplementaryGroups=unknown", "immutable /etc", "state-directory/kubelet is reserved")
	// Only the prefix and the configuration directory reserve an id.
	for _, free := range []string{`extension id at "/usr/lib/demo"`, `extension id at "/opt/demo"`} {
		if strings.Contains(err.Error(), free) {
			t.Errorf("inspection reserved a path outside the private prefix: %q", free)
		}
	}
	for _, entry := range cases[2:] {
		expectInspection(t, err, `protected /etc path at "`+entry.name+`"`)
	}
}

func TestInspectNamedEntries(t *testing.T) {
	bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/demo", content: "program", mode: 0o755},
		{name: "/opt/katl/demo/data", content: "data"},
		{name: "/usr/bin/regular", content: "program", mode: 0o755},
		{name: "/usr/libexec/cni/regular", content: "plugin", mode: 0o755},
		{name: "/usr/bin/absolute", link: "/opt/katl/demo/bin/demo"},
		{name: "/usr/bin/missing", link: "../../opt/katl/demo/bin/missing"},
		{name: "/usr/bin/data", link: "../../opt/katl/demo/data"},
		{name: "/usr/bin/directory", link: "../../opt/katl/demo/bin"},
		{name: "/usr/bin/chained", link: "regular"},
		{name: "/usr/bin/base", link: "crun"},
		{name: "/usr/bin/foreign", link: "../../opt/katl/other/bin/demo"},
		{name: "/usr/bin/detour", link: "../lib/../../opt/katl/demo/bin/demo"},
		{name: "/usr/bin/returning", link: "../../opt/katl/demo/../demo/bin/demo"},
		{name: "/usr/libexec/cni/short", link: "../../opt/katl/demo/bin/demo"},
	}), nil, "cni.plugin", "core")

	_, err := Inspect(bundle, readers, targetfacts.Facts{})

	for _, name := range []string{
		"/usr/bin/regular", "/usr/libexec/cni/regular", "/usr/bin/absolute", "/usr/bin/missing",
		"/usr/bin/data", "/usr/bin/directory", "/usr/bin/chained", "/usr/bin/base", "/usr/bin/foreign",
		"/usr/bin/detour", "/usr/bin/returning", "/usr/libexec/cni/short",
	} {
		expectInspection(t, err, `named entry at "`+name+`"`)
	}
	expectInspection(t, err, `"/opt/katl/demo"`)
}

func TestInspectUnitNamesProgramsByPrefix(t *testing.T) {
	const units = "/usr/lib/systemd/system/"
	refused := []struct{ unit, content string }{
		{"demo-path.service", "[Service]\nExecStart=/usr/bin/demo --serve\n"},
		{"demo-prefixed.service", "[Service]\nExecStartPre=-+\"/usr/bin/demo\" check\n"},
		{"demo-bare.service", "[Service]\nExecReload=demo reload\n"},
		{"demo-second.service", "[Service]\nExecStop=/opt/katl/demo/bin/demo ; demo\n"},
		{"demo-merged.service", "[Service]\nExecCondition=/bin/demo\n"},
		{"demo-argument.service", "[Service]\nExecStart=/usr/bin/env /usr/bin/demo\n"},
		{"demo-flag.service", "[Service]\nExecStart=/opt/katl/demo/bin/demo --helper=/usr//bin/demo\n"},
		{"demo-continued.service", "[Service]\nExecStart=/opt/katl/demo/bin/demo \\\n  /usr/bin/demo\n"},
		{"demo-listener.socket", "[Socket]\nExecStartPost=/usr/bin/demo\n"},
	}
	entries := []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/demo", content: "program", mode: 0o755},
		{name: "/usr/bin/demo", link: "../../opt/katl/demo/bin/demo"},
		{name: units + "demo.service", content: "[Unit]\nDescription=/usr/bin/demo\n[Service]\nEnvironment=NAME=demo\nExecStart=/opt/katl/demo/bin/demo demo --root=/opt/katl/demo\nExecStartPost=true\n"},
		{name: units + "demo.service.d/10-helper.conf", content: "[Service]\nExecStartPost=/usr/bin/demo\n"},
	}
	for _, unit := range refused {
		entries = append(entries, tarEntry{name: units + unit.unit, content: unit.content})
	}
	bundle, readers := inspectionBundle(inspectionImage(t, entries), nil, "core", "systemd.units")

	_, err := Inspect(bundle, readers, targetfacts.Facts{})

	for _, unit := range refused {
		expectInspection(t, err, `systemd unit at "`+units+unit.unit+`"`)
	}
	expectInspection(t, err, `systemd unit at "`+units+`demo.service.d/10-helper.conf"`,
		`names the command entry "demo". Name the program by its path under the prefix, "/opt/katl/demo/bin/demo"`)
	if strings.Contains(err.Error(), `at "`+units+`demo.service":`) {
		t.Errorf("inspection refused a unit that names its programs by their prefix paths:\n%v", err)
	}
}

// An extension's unit must not be able to act on a unit that KatlOS protects.
// Each refused unit would start, stop or rename one, or hides a directive that
// would from a reader that does not parse as systemd does.
func TestInspectUnitRelations(t *testing.T) {
	const units = "/usr/lib/systemd/system/"
	const unit = "[Unit]\n"
	protects := func(directive, name string) string {
		return directive + "= names " + name + ", which KatlOS protects"
	}
	unsupported := func(directive string) string { return directive + "= is not supported" }
	unjudged := func(directive string) string { return directive + "= has the word" }
	refused := []struct{ name, content, want string }{
		{"conflicts.service", unit + "Conflicts=kubelet.service\n", protects("Conflicts", "kubelet.service")},
		{"second-word.service", unit + "Wants=network.target containerd.service\n", protects("Wants", "containerd.service")},
		{"continued.service", unit + "Wants=network.target \\\n# comment\n  sshd.service\n", protects("Wants", "sshd.service")},
		{"binds.service", unit + "BindsTo=containerd.service\n", protects("BindsTo", "containerd.service")},
		{"requires.service", unit + "Requires=containerd.service\n", protects("Requires", "containerd.service")},
		{"stops.service", unit + "PropagatesStopTo=kubelet.service\n", protects("PropagatesStopTo", "kubelet.service")},
		{"upholds.service", unit + "Upholds=kubelet.service\n", protects("Upholds", "kubelet.service")},
		{"overridable.service", unit + "RequiresOverridable=containerd.service\n", protects("RequiresOverridable", "containerd.service")},
		{"agent.service", unit + "Wants=katlc-agent.service\n", protects("Wants", "katlc-agent.service")},
		{"timed.timer", "[Timer]\nUnit=kubelet.service\n", protects("Unit", "kubelet.service")},
		{"wanted.service", "[Install]\nWantedBy=kubelet.service\n", protects("WantedBy", "kubelet.service")},
		{"aliased.service", "[Install]\nAlias=demo2.service\n", unsupported("Alias")},
		{"also.service", "[Install]\nAlso=other.service\n", unsupported("Also")},
		{"required-by.service", "[Install]\nRequiredBy=multi-user.target\n", unsupported("RequiredBy")},
		{"upheld-by.service", "[Install]\nUpheldBy=multi-user.target\n", unsupported("UpheldBy")},
		{"specifier.target", unit + "Wants=%p.service\n", unjudged("Wants")},
		{"quoted.service", unit + "Conflicts=\"kubelet.service\"\n", unjudged("Conflicts")},
		{"escaped.service", "[Service]\nSockets=kat\\lc.socket\n", unjudged("Sockets")},
		// systemd ends each of these lines before the refused directive.
		{"blank.service", unit + "Description=a \\\n\nWants=kubelet.service\n", protects("Wants", "kubelet.service")},
		{"even.service", unit + "Description=a\\\\\nWants=kubelet.service\n", protects("Wants", "kubelet.service")},
		{"spaced.service", unit + "Description=a\\ \nWants=kubelet.service\n", protects("Wants", "kubelet.service")},
		{"marked.service", unit + "\ufeffWants=kubelet.service\n", protects("Wants", "kubelet.service")},
	}
	accepted := []struct{ name, content string }{
		{"ordered.service", unit + "Description=Works with kubelet.service\nAfter=containerd.service %i.service\nBefore=kubelet.service\nPartOf=containerd.service\nRequisite=containerd.service\n"},
		{"escaped-name.service", unit + "Requires=dev-disk-by\\x2dlabel.device\n"},
		{"demo.timer", "[Timer]\nUnit=demo.service\n"},
		{"demo-worker.service", "[Service]\nUser=root\n"},
		{"demo-worker.service.d/10.conf", "[Service]\nUser=root\n"},
		// The chrony and BIRD recipes' relations.
		{"chronyd.service", "[Unit]\nConflicts=systemd-timesyncd.service\nAfter=network.target\n[Service]\nDynamicUser=yes\nUser=chrony\n[Install]\nWantedBy=multi-user.target\n"},
		{"chrony-wait.service", "[Unit]\nRequires=chronyd.service\nAfter=chronyd.service\nBefore=time-sync.target\nWants=time-sync.target\n[Install]\nWantedBy=multi-user.target\n"},
		{"bird.service", "[Unit]\nWants=network-online.target\nAfter=network-online.target\n[Service]\nDynamicUser=yes\n[Install]\nWantedBy=multi-user.target\n"},
	}
	entries := []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: units + "drop-in.service", content: "[Service]\nType=oneshot\n"},
		{name: units + "drop-in.service.d/10.conf", content: "[Unit]\nConflicts=kubelet.service\n"},
	}
	for _, test := range refused {
		entries = append(entries, tarEntry{name: units + test.name, content: test.content})
	}
	for _, test := range accepted {
		entries = append(entries, tarEntry{name: units + test.name, content: test.content})
	}
	bundle, readers := inspectionBundle(inspectionImage(t, entries), nil, "core", "systemd.units")

	_, err := Inspect(bundle, readers, targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()})

	for _, test := range refused {
		expectInspection(t, err, `systemd unit at "`+units+test.name+`": `+test.want)
	}
	expectInspection(t, err, `systemd unit at "`+units+`drop-in.service.d/10.conf": `+protects("Conflicts", "kubelet.service"))
	for _, test := range accepted {
		if strings.Contains(err.Error(), `at "`+units+test.name+`":`) {
			t.Errorf("inspection refused %s:\n%v", test.name, err)
		}
	}
}

// A unit's name alone can reach a protected unit: by activating the unit of the
// same name, or by lending drop-ins to every unit with its prefix.
func TestInspectUnitNames(t *testing.T) {
	const units = "/usr/lib/systemd/system/"
	refused := []string{
		"kubelet.timer", "containerd.socket", "sshd.path", "var.automount",
		"systemd-.service", "systemd-.service.d", "etc-.mount",
		"systemd-@.service", "systemd-@.service.d",
	}
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: units + "kubelet.timer", content: "[Timer]\nOnBootSec=1\n"},
		{name: units + "containerd.socket", content: "[Socket]\nListenStream=/run/demo.sock\n"},
		{name: units + "sshd.path", content: "[Path]\nPathExists=/run/demo\n"},
		{name: units + "var.automount", content: "[Automount]\n"},
		{name: units + "systemd-.service", content: "[Service]\nType=oneshot\n"},
		{name: units + "systemd-.service.d/10.conf", content: "[Service]\nType=oneshot\n"},
		{name: units + "etc-.mount", content: "[Mount]\nWhat=tmpfs\n"},
		{name: units + "systemd-@.service", content: "[Service]\nType=oneshot\n"},
		{name: units + "systemd-@.service.d/10.conf", content: "[Service]\nType=oneshot\n"},
	})
	bundle, readers := inspectionBundle(sysext, nil, "core", "systemd.units")

	_, err := Inspect(bundle, readers, targetfacts.Facts{})

	for _, name := range refused {
		expectInspection(t, err, `systemd.units layout at "`+units+name+`"`)
	}
}

func TestInspectRuntimeHandlerPrograms(t *testing.T) {
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/shim", content: "program", mode: 0o755},
		{name: "/opt/katl/demo/bin/linked", link: "shim"},
		{name: "/opt/katl/demo/data", content: "data"},
		{name: "/usr/bin/containerd-shim-runsc-v1", link: "../../opt/katl/demo/bin/shim"},
	})
	base := pathinventory.Inventory{"usr/bin/containerd-shim-runc-v2": {Type: pathinventory.File}}
	const own = "runtime_type='io.containerd.runsc.v1'\n"
	for _, test := range []struct {
		name, fields string
		base         pathinventory.Inventory
		want         string
		missing      []string
	}{
		{name: "shim command entry", fields: own},
		{name: "shim of the base", fields: "runtime_type='io.containerd.runc.v2'\n", base: base},
		{name: "no shim", fields: "runtime_type='io.containerd.kata.v2'\n", base: base, want: "needs containerd-shim-kata-v2"},
		{name: "unknown base", fields: "runtime_type='io.containerd.runc.v2'\n", want: "needs containerd-shim-runc-v2", missing: []string{"base path inventory"}},
		{name: "no runtime type", fields: "", base: base, want: "names no shim"},
		{name: "runtime type as a path", fields: "runtime_type='/opt/katl/demo/bin/shim'\n", base: base, want: "names no shim"},
		{name: "runtime path", fields: own + "runtime_path='/opt/katl/demo/bin/linked'\n"},
		{name: "runtime path without a shim name", fields: "runtime_type='io.containerd.kata.v2'\nruntime_path='/opt/katl/demo/bin/shim'\n", base: base, want: "needs containerd-shim-kata-v2"},
		{name: "runtime path through an entry", fields: own + "runtime_path='/usr/bin/containerd-shim-runsc-v1'\n", want: "is not an executable file of this image"},
		{name: "runtime path not executable", fields: own + "runtime_path='/opt/katl/demo/data'\n", want: "is not an executable file of this image"},
		{name: "runtime path absent", fields: own + "runtime_path='/opt/katl/demo/bin/absent'\n", want: "is not an executable file of this image"},
		{name: "runtime path leaving the prefix", fields: own + "runtime_path='/opt/katl/demo/../demo/bin/shim'\n", want: "is not an executable file of this image"},
		{name: "empty runtime path", fields: own + "runtime_path=''\n", want: "is not an executable file of this image"},
		{name: "runtime path in another case", fields: own + "Runtime_Path='/usr/bin/crun'\n", want: "Write runtime_path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			confext := inspectionImage(t, []tarEntry{
				{name: inspectConfextPath, content: inspectConfextRelease},
				{name: "/etc/containerd/conf.d/50-demo.toml", content: runtimeDropIn("demo", test.fields)},
			})
			bundle, readers := inspectionBundle(sysext, confext, "containerd.runtime", "core")
			bundle.Requires = slices.Insert(bundle.Requires, 1, extensionfacts.Requirement{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3"]`)})
			bundle.Claims = []extensionfacts.Claim{{Kind: "containerd.runtime", Name: "demo"}}
			facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{ContainerdConfig: 3, ContainerdRuntimePlugin: criRuntimePlugin}, BasePaths: test.base}

			_, err := Inspect(bundle, readers, facts)

			var missing *TargetFactsError
			var got []string
			if errors.As(err, &missing) {
				got = missing.Missing
			}
			if !slices.Equal(got, test.missing) {
				t.Errorf("missing target facts = %q, want %q", got, test.missing)
			}
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			expectInspection(t, err, `containerd.runtime at "/etc/containerd/conf.d/50-demo.toml"`, test.want)
		})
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
	_, err := Inspect(bundle, readers, facts)
	expectInspection(t, err, "reserved integration name", "containerd.runtime", "reserved claim", "configuration version", "hidden.conf")

	bundle, readers = inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), nil, "core")
	bundle.Name = "firmware"
	_, err = Inspect(bundle, readers, facts)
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
			{name: "/etc/containerd/conf.d/50-demo.toml", content: runtimeDropIn(handler, "runtime_type='io.containerd.runc.v2'\n")},
		})
		bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}), confext, "containerd.runtime", "core")
		bundle.Requires = append(bundle.Requires, extensionfacts.Requirement{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["3"]`)})
		bundle.Claims = []extensionfacts.Claim{{Kind: "containerd.runtime", Name: handler}}
		facts.BasePaths = pathinventory.Inventory{"usr/bin/containerd-shim-runc-v2": {Type: pathinventory.File}}

		_, err := Inspect(bundle, readers, facts)
		return err
	}

	refused, admitted := inspect("kata"), inspect("runsc")

	expectInspection(t, refused, "reserved claim", "containerd.runtime/kata")
	if admitted != nil {
		t.Errorf("handler the base does not define was refused: %v", admitted)
	}
}

// A class without a validator is refused whatever its files say, including when
// the manifest declares it.
func TestInspectDeferredPathClass(t *testing.T) {
	const rule = `ACTION=="add", ENV{DEMO}="1"` + "\n"
	const service = "[D-BUS Service]\nName=dev.katl.Demo\nExec=/opt/katl/demo/bin/demo\n"
	for _, test := range []struct{ class, path, content, refused string }{
		{class: "dbus.system", path: "/usr/share/dbus-1/system.d/demo.conf", content: "<busconfig/>\n"},
		{class: "dbus.system", path: "/usr/share/dbus-1/system-services/dev.katl.Demo.service", content: service},
		{class: "dbus.system", path: "/etc/dbus-1/system.d/demo.conf", content: "<busconfig/>\n"},
		{class: "udev.rules", path: "/usr/lib/udev/rules.d/90-demo.rules", content: rule},
		{class: "udev.rules", path: "/etc/udev/rules.d/90-demo.rules", content: rule},
		// A tree class starts at its root directory.
		{class: "firmware", path: "/usr/lib/firmware/demo/blob", content: "firmware", refused: "/usr/lib/firmware"},
		{class: "sysctl", path: "/usr/lib/sysctl.d/90-demo.conf", content: "vm.swappiness=1\n"},
		{class: "sysctl", path: "/etc/sysctl.d/90-demo.conf", content: "vm.swappiness=1\n"},
		{class: "modules-load", path: "/usr/lib/modules-load.d/demo.conf", content: "dummy\n"},
		{class: "modules-load", path: "/etc/modules-load.d/demo.conf", content: "dummy\n"},
		{class: "cdi", path: "/usr/share/cdi/demo.json", content: "{}\n"},
		{class: "cdi", path: "/etc/cdi/demo.json", content: "{}\n"},
	} {
		t.Run(test.path, func(t *testing.T) {
			sysext := []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}
			var confext []byte
			if entry := (tarEntry{name: test.path, content: test.content}); strings.HasPrefix(test.path, "/etc/") {
				confext = inspectionImage(t, []tarEntry{{name: inspectConfextPath, content: inspectConfextRelease}, entry})
			} else {
				sysext = append(sysext, entry)
			}
			bundle, readers := inspectionBundle(inspectionImage(t, sysext), confext, "core", test.class)

			result, err := Inspect(bundle, readers, targetfacts.Facts{})

			refused := cmp.Or(test.refused, test.path)
			expectInspection(t, err, fmt.Sprintf("path class at %q: %s content is not supported", refused, test.class))
			// A release that does not provide the class refuses the bundle too.
			if err := Evaluate(result.Requires, Facts{ABIVersions: []string{ABI}, PathClasses: []string{"core"}}); err == nil || !strings.Contains(err.Error(), test.class) {
				t.Errorf("target admitted a deferred path class: %v", err)
			}
		})
	}
}

func TestInspectReportsADeferredClassOnce(t *testing.T) {
	sysext := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/usr/lib/udev/rules.d/90-demo.rules"},
		{name: "/usr/lib/udev/rules.d/91-demo.rules"},
	})
	bundle, readers := inspectionBundle(sysext, nil, "core", "udev.rules")

	_, err := Inspect(bundle, readers, targetfacts.Facts{})

	expectInspection(t, err, "udev.rules content is not supported")
	if got := strings.Count(err.Error(), "content is not supported"); got != 1 {
		t.Errorf("refusals = %d, want 1:\n%v", got, err)
	}
}

// A release must not advertise a class whose content nothing judges.
func TestAdvertisedPathClassesAreInspected(t *testing.T) {
	facts := abiFacts("2027.1.0-dev.0")
	if len(facts.PathClasses) == 0 {
		t.Fatal("a development build advertises no path class")
	}
	for _, class := range facts.PathClasses {
		if !slices.Contains(inspectedClasses, class) {
			t.Errorf("advertised path class %q has no validator", class)
		}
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
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\n#x\rStateDirectory=kubelet\n#y\rUser=demo\n#z\rConfigurationDirectory=demo\n"},
	})
	bundle, readers := inspectionBundle(sysext, nil, "core", "systemd.units")
	facts := targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()}

	_, err := Inspect(bundle, readers, facts)

	expectInspection(t, err, "state-directory/kubelet is reserved", "User=demo", "immutable /etc", `release record at "`+inspectSysextPath+`"`)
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

			_, err := Inspect(bundle, readers, facts)

			expectInspection(t, err, test.want...)
		})
	}
}

func TestInspectRecord(t *testing.T) {
	bundle, readers, facts := declaredBundle(t)

	record, err := Inspect(bundle, readers, facts)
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
		"usr":                            {Type: "directory"},
		"usr/bin/demo":                   {Type: "symlink", Target: "../../opt/katl/demo/bin/demo"},
		"opt/katl/demo/bin/demo":         {Type: "file"},
		"opt/katl/demo/defaults/current": {Type: "symlink", Target: "../value"},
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
	dropIn := runtimeDropIn("runsc", "runtime_type='io.containerd.runsc.v1'") + "\n[plugins.'" + criRuntimePlugin + "'.containerd.runtimes.runsc.options]\nTypeUrl='x'\n"
	wantHooked := []extensionfacts.HookedFile{
		{Path: "etc/containerd/conf.d/50-demo.toml", SHA256: hashOf(dropIn), Content: []byte(dropIn)},
		{Path: "usr/lib/systemd/system/demo.service", SHA256: hashOf("[Service]\nExecStart=/opt/katl/demo/bin/demo demo\nUser=demo\nStateDirectory=demo\n")},
		{Path: "usr/lib/systemd/system/demo.service.d/10-cache.conf", SHA256: hashOf("[Service]\nDynamicUser=yes\nCacheDirectory=demo-cache\nSupplementaryGroups=netdev\n")},
	}
	if !reflect.DeepEqual(record.HookedFiles, wantHooked) {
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

	record, err := Inspect(bundle, readers, facts)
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

	first, err := Inspect(bundle, readers, facts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Inspect(bundle, readers, other)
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

// A replacement is what the bundle declares, and it holds only beside the
// Conflicts= that makes systemd exclude the two units.
func TestInspectReplacesUnitClaim(t *testing.T) {
	const (
		unit     = "/usr/lib/systemd/system/chronyd.service"
		conflict = "[Unit]\nConflicts=systemd-timesyncd.service\n"
	)
	claim := extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"}
	for _, test := range []struct {
		name, content string
		claims        []extensionfacts.Claim
		// others maps further unit files of the image to their content.
		others   map[string]string
		want     string
		replaces bool
	}{
		{name: "declared beside the conflict", content: conflict, claims: []extensionfacts.Claim{claim}, replaces: true},
		{
			name:    "two units with the conflict",
			content: conflict,
			others:  map[string]string{"/usr/lib/systemd/system/chrony-wait.service": conflict},
			claims:  []extensionfacts.Claim{claim},
			want:    "claim replaces-unit/systemd-timesyncd.service has units chrony-wait.service, chronyd.service with Conflicts=",
		},
		{
			name:     "conflict repeated in a drop-in of the unit",
			content:  conflict,
			others:   map[string]string{"/usr/lib/systemd/system/chronyd.service.d/10-a.conf": conflict},
			claims:   []extensionfacts.Claim{claim},
			replaces: true,
		},
		{
			name:    "conflict in a unit that is not a service",
			content: "[Unit]\n",
			others:  map[string]string{"/usr/lib/systemd/system/chrony.timer": conflict},
			claims:  []extensionfacts.Claim{claim},
			want:    "is replaced by chrony.timer, which is not a service with a concrete name",
		},
		{name: "conflict without the claim", content: conflict},
		{
			name:    "claim without the conflict",
			content: "[Unit]\nAfter=systemd-timesyncd.service\n",
			claims:  []extensionfacts.Claim{claim},
			want:    "claim replaces-unit/systemd-timesyncd.service needs a unit of the image with Conflicts=",
		},
		{
			name:    "conflict outside the unit section",
			content: "[Service]\nConflicts=systemd-timesyncd.service\n",
			claims:  []extensionfacts.Claim{claim},
			want:    "needs a unit of the image with Conflicts=",
		},
		{
			name:    "protected unit",
			content: "[Unit]\nConflicts=sshd.service\n",
			claims:  []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: "sshd.service"}},
			want:    `invalid replaces-unit claim name "sshd.service"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			entries := []tarEntry{
				{name: inspectSysextPath, content: inspectSysextRelease},
				{name: unit, content: test.content},
			}
			for name, content := range test.others {
				entries = append(entries, tarEntry{name: name, content: content})
			}
			bundle, readers := inspectionBundle(inspectionImage(t, entries), nil, "core", "systemd.units")
			bundle.Claims = test.claims

			result, err := Inspect(bundle, readers, targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()})

			if test.want != "" {
				expectInspection(t, err, test.want)
				return
			}
			if err != nil {
				t.Fatalf("Inspect() error = %v", err)
			}
			var replacer string
			if test.replaces {
				replacer = "chronyd.service"
			}
			if got := slices.Contains(result.Claims, claim); got != test.replaces || result.Replacers[claim.Name] != replacer {
				t.Fatalf("claims = %v, replacers = %v, want replacement %v", result.Claims, result.Replacers, test.replaces)
			}
		})
	}
}
