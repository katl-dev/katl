package vmtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const reportExtension = "vmtest-report"

// runExtensionRuntimeReport requires the containerd handler that a plan reports
// to be what containerd itself reads, for an operator file that sets one option
// of an extension's handler and then for a file that replaces the extension's
// drop-in. Both plans read the handler from the record that the node keeps.
// configuration selects no extension. reboot boots the named generation.
func runExtensionRuntimeReport(t *testing.T, ctx context.Context, guest *GuestControl, result Result, katlctl katlctlRunner, endpoint, configuration string, reboot func(generationID string) *GuestControl) {
	t.Helper()
	recordAsDevelopment(t, ctx, guest, currentGenerationFromGuest(t, ctx, guest))
	facts := guestTargetFacts(t, ctx, guest)
	registry := serveGuestExtensionRegistry(t, ctx, guest,
		runtimeReportExtensionRequest(t, ctx, facts, guestOSReleaseValue(t, ctx, guest, "SYSEXT_LEVEL")))
	// The restarted agent is active before it accepts management connections.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if _, err := runKatlctlOutcome(t, ctx, result, katlctl, reportExtension+"-agent-ready", "node", "status", "cp-1"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("management agent did not return after trusting the registry: %v", err)
		}
	}

	plugin := facts.Interfaces.ContainerdRuntimePlugin
	repository, _, _ := strings.Cut(registry.refs[0], ":v1@")
	version := 200
	// step plans and applies the extension beside the named operator drop-in,
	// boots the result and compares the plan with containerd's own reading.
	step := func(name, file, body string) map[string]string {
		t.Helper()
		version++
		desired := strings.Replace(configuration, `desiredVersion: "101"`, fmt.Sprintf(`desiredVersion: "%d"`, version), 1)
		if file != "" {
			const sets = "      sets:\n"
			if !strings.Contains(desired, sets) {
				t.Fatalf("the node configuration has no file sets:\n%s", desired)
			}
			content := fmt.Sprintf("version = %d\n[plugins.'%s'.containerd.runtimes.%s%s", facts.Interfaces.ContainerdConfig, plugin, reportExtension, body)
			desired = strings.Replace(desired, sets, sets+"        "+reportExtension+":\n          files:\n            - path: /etc/containerd/conf.d/"+file+
				"\n              content: |\n                "+strings.ReplaceAll(strings.TrimSuffix(content, "\n"), "\n", "\n                ")+"\n", 1)
		}
		change := filepath.Join(t.TempDir(), name+".yaml")
		if err := os.WriteFile(change, []byte(desired+"  systemExtensionSelections:\n    - bundle: "+registry.refs[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		args := append([]string{"node", "apply", "--node", "cp-1", "--output", "json", "--plan"}, configApplyConfigArgs(change)...)
		var plan agentapi.ConfigValidationResult
		mustUnmarshalProtoJSON(t, runKatlctl(t, ctx, result, katlctl, name+"-plan", args...), &plan)
		effective := map[string]string{}
		for _, field := range plan.GetContainerdRuntimes() {
			if field.GetHandler() != reportExtension {
				t.Errorf("%s reports the handler %q, which no extension defines", name, field.GetHandler())
			}
			if field.GetOverriddenBy() == "" {
				effective[field.GetField()] = field.GetSource() + " " + field.GetValue()
			}
		}

		generationID := "2026.11.22-" + name
		submitKatlctlConfigApply(t, ctx, result, katlctl, endpoint, name, "next-boot", generationID, change, false)
		guest = reboot(generationID)

		read, _, err := targetfacts.DecodeContainerdConfig([]byte(guestRun(t, ctx, guest, name+"-dump", "/usr/bin/containerd", "config", "dump")))
		if err != nil {
			t.Fatalf("%s: read containerd's configuration: %v", name, err)
		}
		for _, key := range []string{"plugins", plugin, "containerd", "runtimes", reportExtension} {
			read, _ = read[key].(map[string]any)
		}
		for _, field := range plan.GetContainerdRuntimes() {
			if field.GetOverriddenBy() != "" {
				continue
			}
			var value any = read
			for _, key := range strings.Split(field.GetField(), ".") {
				table, _ := value.(map[string]any)
				value = table[key]
			}
			if got, err := json.Marshal(value); err != nil || string(got) != field.GetValue() {
				t.Errorf("%s: containerd reads %s = %s, the plan reports %s from %s", name, field.GetField(), got, field.GetValue(), field.GetSource())
			}
		}
		// Fields that the report drops with the extension's file are unset.
		if _, reported := effective["privileged_without_host_devices"]; !reported && read["privileged_without_host_devices"] == true {
			t.Errorf("%s: containerd reads privileged_without_host_devices, which the plan does not report", name)
		}
		return effective
	}
	extension := func(value any) string {
		return "extension " + strconv.Quote(repository) + " " + fmt.Sprint(value)
	}

	shipped := step("runtime-report-extension", "", "")
	if got, want := shipped["options.ConfigPath"], extension(`"/etc/vmtest-extension.toml"`); got != want {
		t.Errorf("the extension alone reports options.ConfigPath %q, want %q", got, want)
	}

	merged := step("runtime-report-option", "90-"+reportExtension+".toml", ".options]\nConfigPath = '/etc/vmtest-operator.toml'\n")
	if got, want := merged["options.ConfigPath"], `host configuration "/etc/vmtest-operator.toml"`; got != want {
		t.Errorf("the operator's option reports %q, want %q", got, want)
	}
	if got, want := merged["runtime_type"], extension(`"io.containerd.vmtest.v1"`); got != want {
		t.Errorf("the extension's runtime type reports %q, want %q", got, want)
	}

	replaced := step("runtime-report-replaced", "50-"+reportExtension+".toml", "]\nruntime_type = 'io.containerd.vmtest.v1'\n")
	if got, want := replaced["runtime_type"], `host configuration "io.containerd.vmtest.v1"`; got != want || len(replaced) != 1 {
		t.Errorf("a file at the extension's path reports %q, want only its runtime type from %q", replaced, want)
	}
}

// runtimeReportExtensionRequest builds a v3 extension that defines a handler,
// whose record keeps the drop-in.
func runtimeReportExtensionRequest(t *testing.T, ctx context.Context, facts targetfacts.Facts, level string) systemextensionbundle.BuildRequest {
	t.Helper()
	render := func(record extensionrecord.Record) string {
		t.Helper()
		data, err := record.Render()
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	prefix := "/" + extensionrecord.Prefix(reportExtension)
	version := strconv.Itoa(facts.Interfaces.ContainerdConfig)
	const shim = "containerd-shim-vmtest-v1"

	sysext, _ := prefixImages(t, ctx, map[string]prefixEntry{
		"usr/lib/extension-release.d/extension-release." + reportExtension: {content: render(extensionrecord.V3Sysext(level, "x86-64", systemextensionbundle.ABI))},
		prefix[1:] + "/bin/" + shim:                                        {mode: 0o755, content: "#!/bin/sh\nexec /usr/bin/containerd-shim-runc-v2 \"$@\"\n"},
		"usr/bin/" + shim:                                                  {link: "../.." + prefix + "/bin/" + shim},
	})
	confext, _ := prefixImages(t, ctx, map[string]prefixEntry{
		"etc/extension-release.d/extension-release." + reportExtension + "-conf": {content: render(extensionrecord.V3Confext("x86-64", systemextensionbundle.ABI))},
		"etc/containerd/conf.d/50-" + reportExtension + ".toml": {content: "version = " + version + "\n[plugins.'" + facts.Interfaces.ContainerdRuntimePlugin +
			"'.containerd.runtimes." + reportExtension + "]\nruntime_type = 'io.containerd.vmtest.v1'\nprivileged_without_host_devices = true\n" +
			"[plugins.'" + facts.Interfaces.ContainerdRuntimePlugin + "'.containerd.runtimes." + reportExtension + ".options]\nConfigPath = '/etc/vmtest-extension.toml'\n"},
	})
	request := systemextensionbundle.BuildRequest{
		Name: reportExtension, ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64",
		SupportedRuntimeInterfaces: []string{level}, CreatedAt: time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC),
		Payloads: []systemextensionbundle.Input{
			{Path: sysext, Role: systemextensionbundle.SysextRole, FileName: reportExtension + ".raw"},
			{Path: confext, Role: systemextensionbundle.ConfextRole, MediaType: systemextensionbundle.ConfextMediaType, FileName: reportExtension + "-conf.raw"},
		},
	}
	requires := []extensionfacts.Requirement{
		{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["` + version + `"]`)},
		provided("containerd.runtime"), provided("core"),
	}
	claim := extensionfacts.Claim{Kind: "containerd.runtime", Name: reportExtension}
	inspectV3Extension(t, request, facts, requires, claim)
	request.Requires = append([]extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"` + systemextensionbundle.ABI + `"`)},
	}, requires...)
	request.Claims = []extensionfacts.Claim{claim}
	return request
}
