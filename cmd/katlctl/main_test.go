package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/bootstrap/kubeconfig"
	"github.com/katl-dev/katl/internal/bootstrap/readiness"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/katl-dev/katl/internal/vmtest"
	vmtestpb "github.com/katl-dev/katl/internal/vmtest/proto"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestVersion(t *testing.T) {
	oldVersion, oldCommit, oldDate := version, commit, date
	version, commit, date = "dev", "abc123", "2026-06-05T00:00:00Z"
	t.Cleanup(func() {
		version, commit, date = oldVersion, oldCommit, oldDate
	})

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if got, want := stdout.String(), "katlctl version=dev commit=abc123 date=2026-06-05T00:00:00Z\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(version) error = %v", err)
	}
	if got, want := stdout.String(), "katlctl version=dev commit=abc123 date=2026-06-05T00:00:00Z\n"; got != want {
		t.Fatalf("version stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("version stderr = %q, want empty", stderr.String())
	}
}

func TestRootHelpShowsCommandGroups(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "katlctl installs and manages KatlOS nodes") {
		t.Fatalf("stdout = %q, missing product description", out)
	}
	for command, description := range map[string]string{
		"cluster": "Cluster lifecycle operations",
		"config":  "Prepare, validate, and compare cluster configuration",
		"context": "Save and inspect workstation contexts",
		"node":    "Manage individual KatlOS nodes",
	} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == command && strings.Contains(line, description) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("stdout = %q, missing command %q with description %q", out, command, description)
		}
	}
	if !strings.Contains(out, "completion") {
		t.Fatalf("shell completion is not discoverable: %s", out)
	}
	for _, obsolete := range []string{"\n  host ", "\n  wipe "} {
		if strings.Contains(out, obsolete) {
			t.Fatalf("stdout = %q, contains obsolete top-level command %q", out, obsolete)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestEveryCommandHelpShowsOneMinimumInvocation(t *testing.T) {
	root := newKatlctlCommand(context.Background(), io.Discard, io.Discard)
	var commands []*cobra.Command
	var collect func(*cobra.Command)
	collect = func(command *cobra.Command) {
		if command.Hidden {
			return
		}
		commands = append(commands, command)
		for _, child := range command.Commands() {
			collect(child)
		}
	}
	collect(root)

	for _, command := range commands {
		path := command.CommandPath()
		example := strings.TrimSpace(command.Example)
		if example == "" {
			t.Errorf("%s has no minimum invocation example", path)
			continue
		}
		if !strings.HasPrefix(example, path) {
			t.Errorf("%s example = %q, want command path prefix", path, example)
		}
		argv := strings.Fields(example)
		if len(argv) == 0 || argv[0] != "katlctl" {
			t.Errorf("%s example = %q, want a parseable katlctl invocation", path, example)
		}
		var help bytes.Buffer
		command.SetOut(&help)
		if err := command.Help(); err != nil {
			t.Errorf("%s help error = %v", path, err)
			continue
		}
		if !strings.Contains(help.String(), "Examples:\n"+example+"\n") {
			t.Errorf("%s help does not show its minimum invocation:\n%s", path, help.String())
		}
	}
}

func TestRoutineRemoteExamplesDeclareClusterConfig(t *testing.T) {
	root := newKatlctlCommand(context.Background(), io.Discard, io.Discard)
	for _, path := range []string{
		"cluster apply", "cluster bootstrap", "cluster status", "cluster wipe", "kubernetes upgrade",
		"node reboot", "node shutdown", "node status", "node upgrade", "node wipe",
		"operations list", "operations status",
	} {
		command, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatalf("find %s: %v", path, err)
		}
		if !strings.Contains(command.Example, "--config cluster.yaml") {
			t.Errorf("%s minimum invocation silently depends on workstation state: %s", command.CommandPath(), command.Example)
		}
	}
}

func TestLocalMinimumInvocationsExecute(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"config", "schema"}, {"context", "path"}} {
		var stdout, stderr bytes.Buffer
		if err := run(context.Background(), args, &stdout, &stderr); err != nil {
			t.Errorf("katlctl %s: %v", strings.Join(args, " "), err)
		}
		if stdout.Len() == 0 || stderr.Len() != 0 {
			t.Errorf("katlctl %s stdout=%q stderr=%q", strings.Join(args, " "), stdout.String(), stderr.String())
		}
	}
}

func TestClusterBootstrapHelpLeadsWithUnifiedConfigInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "bootstrap", "--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	help := stdout.String()
	for _, want := range []string{
		"ClusterConfig YAML or Katl config bundle",
		"katlctl cluster bootstrap --config cluster.yaml",
		"--config string",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("help is missing %q:\n%s", want, help)
		}
	}
	for _, obsolete := range []string{"--source", "--config-bundle"} {
		if strings.Contains(help, obsolete) {
			t.Fatalf("help exposes obsolete config input %q:\n%s", obsolete, help)
		}
	}
}

func TestPublicHelpHidesInternalOperationAndTestInputs(t *testing.T) {
	root := newKatlctlCommand(context.Background(), io.Discard, io.Discard)
	var visit func(*cobra.Command)
	visit = func(command *cobra.Command) {
		if command.Hidden {
			return
		}
		var help bytes.Buffer
		command.SetOut(&help)
		if err := command.Help(); err != nil {
			t.Errorf("%s help: %v", command.CommandPath(), err)
			return
		}
		for _, internal := range []string{"--vmtest-transcript-dir", "--kubernetes-bundle", "--actor", "--source-id", "--candidate-generation", "--active-generation", "--config-name", "--rollout-id"} {
			if strings.Contains(help.String(), internal) {
				t.Errorf("%s exposes internal input %s", command.CommandPath(), internal)
			}
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(root)
}

func TestConfigInputFlagsUseOneName(t *testing.T) {
	want := map[string]bool{
		"katlctl management identity create": true,
		"katlctl management identity export": true,
		"katlctl cluster apply":              true,
		"katlctl node join":                  true,
		"katlctl cluster etcd members":       true,
		"katlctl cluster etcd remove":        true,
		"katlctl cluster status":             true,
		"katlctl context save":               true,
		"katlctl cluster bootstrap":          true,
		"katlctl cluster wipe":               true,
		"katlctl config render-node":         true,
		"katlctl install apply":              true,
		"katlctl install ssh":                true,
		"katlctl kubernetes upgrade":         true,
		"katlctl operations list":            true,
		"katlctl operations status":          true,
		"katlctl node apply":                 true,
		"katlctl node apply validate":        true,
		"katlctl node reboot":                true,
		"katlctl node shutdown":              true,
		"katlctl node status":                true,
		"katlctl node upgrade":               true,
		"katlctl node wipe":                  true,
		"katlctl system-extension status":    true,
	}
	root := newKatlctlCommand(context.Background(), io.Discard, io.Discard)
	var visit func(*cobra.Command)
	visit = func(command *cobra.Command) {
		path := command.CommandPath()
		if flag := command.Flags().Lookup("config"); flag != nil {
			delete(want, path)
		}
		for _, obsolete := range []string{"source", "config-bundle", "file"} {
			if command.Flags().Lookup(obsolete) != nil {
				t.Errorf("%s still exposes --%s instead of --config", path, obsolete)
			}
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(root)
	for path := range want {
		t.Errorf("%s does not expose --config", path)
	}
}

func TestCommandGroupsExposeOneSupportedPath(t *testing.T) {
	tests := []struct {
		group     string
		required  []string
		forbidden []string
	}{
		{group: "node", required: []string{"reboot", "shutdown", "status", "upgrade", "wipe"}, forbidden: []string{"apply"}},
		{group: "cluster", required: []string{"apply", "bootstrap", "status", "wipe"}, forbidden: []string{"enroll", "kubeadm-control-plane-config"}},
		{group: "kubernetes", required: []string{"identity", "upgrade"}, forbidden: []string{"apply-config"}},
		{group: "config", required: []string{"bundle", "init", "schema", "validate"}, forbidden: []string{"apply", "path", "topology"}},
		{group: "context", required: []string{"current", "list", "path", "save", "show", "use"}},
	}
	for _, test := range tests {
		t.Run(test.group, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), []string{test.group, "--help"}, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v", err)
			}
			out := stdout.String()
			for _, command := range test.required {
				if !strings.Contains(out, command) {
					t.Fatalf("stdout = %q, missing command %q", out, command)
				}
			}
			for _, command := range test.forbidden {
				if strings.Contains(out, command) {
					t.Fatalf("stdout = %q, contains obsolete command %q", out, command)
				}
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestRootWithoutArgumentsPrintsHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), nil, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Usage:") || !strings.Contains(stdout.String(), "katlctl config init cluster.yaml --installer 192.0.2.10") {
		t.Fatalf("stdout = %q, want useful root help", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestCommandGroupsWithoutArgumentsPrintHelp(t *testing.T) {
	for _, group := range []string{"cluster", "config", "context", "install", "kubernetes", "node", "operations"} {
		t.Run(group, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), []string{group}, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !strings.Contains(stdout.String(), "Usage:") || !strings.Contains(stdout.String(), "Available Commands:") {
				t.Fatalf("stdout = %q, want useful group help", stdout.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestNestedCommandTyposFailWithSuggestions(t *testing.T) {
	tests := []struct {
		args       []string
		command    string
		suggestion string
	}{
		{args: []string{"cluster", "bootstra"}, command: "bootstra", suggestion: "bootstrap"},
		{args: []string{"config", "validae"}, command: "validae", suggestion: "validate"},
		{args: []string{"context", "shw"}, command: "shw", suggestion: "show"},
		{args: []string{"install", "stats"}, command: "stats", suggestion: "status"},
		{args: []string{"node", "upgade"}, command: "upgade", suggestion: "upgrade"},
		{args: []string{"kubernetes", "upgrde"}, command: "upgrde", suggestion: "upgrade"},
		{args: []string{"operations", "stats"}, command: "stats", suggestion: "status"},
	}
	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), test.args, &stdout, &stderr)
			if err == nil {
				t.Fatal("run() error = nil")
			}
			for _, want := range []string{`unknown command "` + test.command + `"`, "Did you mean this?", test.suggestion} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("run() error = %q, missing %q", err, want)
				}
			}
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("stdout=%q stderr=%q, want no misleading help", stdout.String(), stderr.String())
			}
		})
	}
}

func TestMissingRequiredInputsFail(t *testing.T) {
	for _, args := range [][]string{{"node", "upgrade"}, {"node", "wipe"}, {"kubernetes", "upgrade"}} {
		t.Run(strings.Join(args, "/"), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "required") {
				t.Fatalf("incomplete command error = %v", err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("incomplete command produced a success result: %s", stdout.String())
			}
			if err := run(context.Background(), append(args, "--help"), &stdout, &stderr); err != nil {
				t.Fatalf("explicit help failed: %v", err)
			}
		})
	}
}

func TestHostUpgradeHelpLeadsWithClusterConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"node", "upgrade", "--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	for _, want := range []string{
		"Use the same ClusterConfig used to install the node",
		"--artifact string",
		"--config string",
		"--node string",
		"--endpoint string",
		"optional saved context created by 'katlctl context save'",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout = %q, missing %q", stdout.String(), want)
		}
	}
	for _, hidden := range []string{"--actor", "--context-file", "--no-wait"} {
		if strings.Contains(stdout.String(), hidden) {
			t.Fatalf("stdout = %q, exposes internal flag %q", stdout.String(), hidden)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestManagementTargetEndpointOverridePreservesIdentity(t *testing.T) {
	configPath := writeClusterConfig(t)
	target, err := resolveManagementTarget(context.Background(), managementTargetOptions{clusterConfigPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	if target.nodeName != "cp-1" || target.endpoint.String() != "10.0.0.11:9443" {
		t.Fatalf("target = %#v", target)
	}

	for _, opts := range []managementTargetOptions{
		{clusterConfigPath: configPath, nodeName: "cp-1", endpoint: "192.0.2.44"},
		{nodeName: "cp-1", endpoint: "192.0.2.44"},
	} {
		got, err := resolveManagementTarget(context.Background(), opts)
		if err != nil || got.endpoint.String() != "192.0.2.44:9443" || got.nodeName != target.nodeName || got.enrollmentID != target.enrollmentID {
			t.Fatalf("override lost node binding: %#v, %v", got, err)
		}
	}

	bundlePath, _ := writeConfigBundle(t)
	target, err = resolveManagementTarget(context.Background(), managementTargetOptions{clusterConfigPath: bundlePath})
	if err != nil {
		t.Fatal(err)
	}
	if target.nodeName != "cp-1" || target.endpoint.String() != "10.0.0.11:9443" {
		t.Fatalf("bundle target = %#v", target)
	}
}

func TestManagementTargetMissingSourceExplainsRecovery(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "missing-katlctl.yaml"))
	_, err := resolveManagementTarget(context.Background(), managementTargetOptions{nodeName: "cp-1"})
	if err == nil {
		t.Fatal("resolveManagementTarget(context.Background(), ) error = nil")
	}
	for _, want := range []string{"--config cluster.yaml", "--endpoint ADDRESS", "katlctl context save --config cluster.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, missing %q", err, want)
		}
	}
}

func TestClusterCommandsMissingSourceExplainRecovery(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "missing-katlctl.yaml"))
	for _, args := range [][]string{{"cluster", "status"}, {"kubernetes", "upgrade", "--plan"}} {
		var stdout, stderr bytes.Buffer
		err := run(context.Background(), args, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "use --config cluster.yaml") {
			t.Errorf("katlctl %s error = %v", strings.Join(args, " "), err)
		}
	}
}

func TestManagementEndpointAcceptsOperatorAddressForms(t *testing.T) {
	tests := map[string]string{
		"192.0.2.44":            "192.0.2.44:9443",
		"node.home.arpa":        "node.home.arpa:9443",
		"node.home.arpa:10443":  "node.home.arpa:10443",
		"tcp://node.home.arpa":  "node.home.arpa:9443",
		"tcp://[2001:db8::44]/": "[2001:db8::44]:9443",
	}
	for input, want := range tests {
		t.Run(input, func(t *testing.T) {
			got, err := parseEndpointFlag(input)
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != want {
				t.Fatalf("parseEndpointFlag(%q) = %q, want %q", input, got, want)
			}
		})
	}
}

func TestManagementEndpointRejectsInvalidOperatorAddress(t *testing.T) {
	for _, input := range []string{"node:99999", "node:0", "node:abc", "ftp://node.home.arpa", "tcp://node.home.arpa/path", "tcp://user@node.home.arpa", "bad host"} {
		t.Run(input, func(t *testing.T) {
			if got, err := parseEndpointFlag(input); err == nil || !strings.Contains(err.Error(), "--endpoint") {
				t.Fatalf("parseEndpointFlag(%q) = %v, %v; want an --endpoint error", input, got, err)
			}
		})
	}
}

func TestOutputFormatValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"context", "show", "--output", "yaml"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), `--output = "yaml", want text or json`) {
		t.Fatalf("run() error = %v, want output validation", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
}

func TestConfigPathCommandUsesUserConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KATLCTL_CONFIG", "")
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"context", "path"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if got, want := strings.TrimSpace(stdout.String()), filepath.Join(configDir, "katl", "katlctl.yaml"); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestConfigPathCommandPrintsResolvedPath(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", "")
	t.Setenv("KATLCTL_CONFIG_DIR", configDir)

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"context", "path"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if got, want := strings.TrimSpace(stdout.String()), filepath.Join(configDir, "katlctl.yaml"); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestConfigBundleCommandWritesBundle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", "")
	t.Setenv("KATLCTL_CONFIG_DIR", filepath.Join(dir, "config"))
	sourcePath := filepath.Join(dir, "cluster.yaml")
	outputPath := filepath.Join(dir, "homelab.katlcfg")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	var stdout, stderr bytes.Buffer
	createTestManagementSecrets(t, sourcePath)
	if err := run(context.Background(), []string{"config", "bundle", sourcePath, "--output", outputPath}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "Created management identity") {
		t.Fatalf("compilation created management authority: %q", stderr.String())
	}
	info, err := os.Stat(outputPath)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	if info.Size() == 0 {
		t.Fatalf("output bundle is empty")
	}
	var report struct {
		Kind   string `json:"kind"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, stdout.String())
	}
	if report.Kind != "ConfigBundleReport" || report.Output != outputPath || strings.Contains(stdout.String(), "Digest") {
		t.Fatalf("report = %#v", report)
	}
}

func TestConfigBundleCommandBindsPXEImageAsOperationInput(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	metadataPath := filepath.Join(dir, "katlos-install.squashfs.json")
	outputPath := filepath.Join(dir, "homelab.katlcfg")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatal(err)
	}
	metadata := `{"apiVersion":"katl.dev/v1alpha1","kind":"KatlOSImageArtifact","imageRole":"install","format":"squashfs","version":"2026.7.0-test","architecture":"x86_64","runtimeInterface":"katl-runtime-1","sizeBytes":1234,"sha256":"` + strings.Repeat("a", 64) + `"}`
	if err := os.WriteFile(metadataPath, []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}
	imageURL := "https://boot.example.test/katlos-install.squashfs"
	createTestManagementSecrets(t, sourcePath)
	if err := run(context.Background(), []string{
		"config", "bundle", sourcePath,
		"--output", outputPath,
		"--katlos-image-url", imageURL,
		"--katlos-image-metadata", metadataPath,
	}, io.Discard, io.Discard); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	selected, err := configbundle.ReadSelectedNodeFile(outputPath, configbundle.ReadOptions{NodeName: "cp-1"})
	if err != nil {
		t.Fatalf("ReadSelectedNodeFile() error = %v", err)
	}
	if selected.InstallManifest.KatlosImage.URL != imageURL || selected.InstallManifest.KatlosImage.Version != "2026.7.0-test" {
		t.Fatalf("PXE image = %#v", selected.InstallManifest.KatlosImage)
	}
}

func TestConfigRenderNodeFromSource(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{
		"config", "render-node",
		"--config", sourcePath,
		"--node", "cp-1",
		"--desired-version", "2",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	request, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(stdout.String()), configapply.TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("decode rendered node config: %v\n%s", err, stdout.String())
	}
	if request.SourceID != "lab" || request.DesiredVersion != "2" || request.ApplyMode != generation.ApplyModeAuto {
		t.Fatalf("rendered request metadata = %#v", request)
	}
	overlay := request.NodeOverrides["cp-1"]
	if overlay.Identity == nil || overlay.Identity.Hostname != "cp-1" || len(overlay.Identity.AuthorizedKeys) != 1 {
		t.Fatalf("rendered node overlay = %#v", overlay)
	}
	if overlay.SystemRole != "control-plane" || overlay.Kubernetes == nil || overlay.Kubernetes.Kubeadm.ConfigRef != "control-plane" {
		t.Fatalf("rendered node overlay operation state = %#v", overlay)
	}
}

func TestConfigRenderNodeFromMediaBundle(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatal(err)
	}
	archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	bundlePath := filepath.Join(dir, "cluster.katlcfg")
	if err := os.WriteFile(bundlePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{
		"config", "render-node",
		"--config", bundlePath,
		"--node", "cp-1",
		"--desired-version", "2",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	request, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(stdout.String()), configapply.TrustedBundleRequest{})
	if err != nil {
		t.Fatalf("decode rendered node config: %v\n%s", err, stdout.String())
	}
	if request.SourceID != "lab" || request.DesiredVersion != "2" {
		t.Fatalf("rendered request metadata = %#v", request)
	}
}

func TestConfigValidateResolvesWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	outputPath := filepath.Join(dir, "homelab.katlcfg")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "validate", sourcePath, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "cluster.yaml" {
		t.Fatalf("validation wrote files: %#v", entries)
	}
	var report configValidationReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, stdout.String())
	}
	if report.Kind != "ClusterConfigValidation" || report.ClusterName != "lab" || report.Source != sourcePath {
		t.Fatalf("report = %#v", report)
	}
	if strings.Contains(stdout.String(), "Digest") || strings.Contains(stdout.String(), "artifactVersion") {
		t.Fatalf("report exposes integrity plumbing = %s", stdout.String())
	}
	if len(report.Nodes) != 1 || report.Nodes[0] != (configValidationNode{Name: "cp-1", ControlPlane: true}) {
		t.Fatalf("resolved nodes = %#v", report.Nodes)
	}

	stdout.Reset()
	createTestManagementSecrets(t, sourcePath)
	if err := run(context.Background(), []string{"config", "bundle", sourcePath, "--output", outputPath}, &stdout, &stderr); err != nil {
		t.Fatalf("bundle run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	var bundleReport configBundleReport
	if err := json.Unmarshal(stdout.Bytes(), &bundleReport); err != nil {
		t.Fatalf("decode bundle stdout: %v\n%s", err, stdout.String())
	}
	if bundleReport.Output != outputPath || strings.Contains(stdout.String(), "Digest") {
		t.Fatalf("bundle report = %#v\n%s", bundleReport, stdout.String())
	}
}

func TestWriteCompilationWarningsShowsPublicPathNodeAndPinnedValue(t *testing.T) {
	var stderr bytes.Buffer
	warning := configbundle.CompilationWarning{
		Path:           `spec.nodes["worker-1"].systemExtensions[repository="registry.example/katl-dev/bird"].bundle`,
		Node:           "worker-1",
		Message:        "mutable system-extension reference resolved to sha256:abc",
		SuggestedValue: "registry.example/extensions/bird:v1@sha256:abc",
	}
	if err := writeCompilationWarnings(&stderr, []configbundle.CompilationWarning{warning}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{warning.Path, "node worker-1", warning.Message, warning.SuggestedValue} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning output %q does not contain %q", stderr.String(), want)
		}
	}
}

func TestConfigValidateReportsNestedFieldPath(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	source := strings.Replace(configBundleSource(), "systemDisk:\n          byID:", "systemDisk:\n          unsupportedSelector: true\n          byID:", 1)
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"config", "validate", sourcePath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "spec.nodes[\"cp-1\"].install.systemDisk.unsupportedSelector: field is not supported") {
		t.Fatalf("run() error = %v, want nested field path", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
	}
}

func TestConfigValidateAggregatesPublicErrorsInStablePathOrder(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	source := `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: invalid
spec:
  kubernetes: {}
  defaults:
    kubernetes:
      address: 10.0.0.10
      kubelet: {}
    storage:
      disks: []
  nodes:
    - name: node-b
      kubernetes:
        address: 10.0.0.0/24
        kubelet: {}
      install:
        systemDisk:
          byID: /dev/disk/by-id/node-b-root
          size: "5XB"
      unsupported: true
    - name: node-a
      controlPlane: true
      access:
        ssh:
          authorizedKeys:
            - not-an-ssh-key
      install: {}
      kubernetes:
        taints:
          - key: dedicated
            effect: Sometimes
`
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	validate := func() string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"config", "validate", sourcePath}, &stdout, &stderr)
		if err == nil {
			t.Fatal("config validate error = nil")
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
		}
		return err.Error()
	}
	first := validate()
	if second := validate(); second != first {
		t.Fatalf("validation order changed between runs:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	wants := []string{
		"spec.defaults.kubernetes.address is not allowed; Kubernetes address must be set per node (line 9)",
		"spec.defaults.kubernetes.kubelet.configFile is required (line 10)",
		"spec.defaults.storage.disks: field is not supported (line 12)",
		"spec.kubernetes.version is required; set an exact version such as v1.36.1 (line 6)",
		`spec.nodes["node-a"].access.ssh.authorizedKeys[0] must be an SSH public key (line 28)`,
		`spec.nodes["node-a"].install.systemDisk is required (line 29)`,
		`spec.nodes["node-a"].kubernetes.taints[0].effect "Sometimes" is unsupported (line 33)`,
		`spec.nodes["node-b"].access.ssh.authorizedKeys must not be empty (line 14)`,
		`spec.nodes["node-b"].install.systemDisk: size "5XB" has unknown unit "XB"; use B, KB, MB, GB, TB, PB, KiB, MiB, GiB, TiB, or PiB (line 20)`,
		`spec.nodes["node-b"].kubernetes.address: "10.0.0.0/24" must be a literal unicast IP address (line 16)`,
		`spec.nodes["node-b"].kubernetes.kubelet.configFile is required (line 17)`,
		`spec.nodes["node-b"].unsupported: field is not supported (line 22)`,
	}
	previous := -1
	for _, want := range wants {
		index := strings.Index(first, want)
		if index < 0 {
			t.Fatalf("validation output is missing %q:\n%s", want, first)
		}
		if index <= previous {
			t.Fatalf("validation output is not in public path order at %q:\n%s", want, first)
		}
		previous = index
	}
	for _, internal := range []string{"targetDisk", "install.volumes", "sets", "notify", "configbundle."} {
		if strings.Contains(first, internal) {
			t.Fatalf("validation output exposes internal name %q:\n%s", internal, first)
		}
	}
}

func TestConfigValidateAggregatesPublicSourceTypeErrors(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	source := `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
spec:
  kubernetes:
    version: []
  defaults:
    kernel: []
    unknown: true
  nodes: {}
`
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"config", "validate", sourcePath}, &stdout, &stderr)
	if err == nil {
		t.Fatal("config validate error = nil")
	}
	for _, want := range []string{
		"spec.defaults.kernel must be an object (line 7)",
		"spec.defaults.unknown: field is not supported (line 8)",
		"spec.kubernetes.version must be a string (line 5)",
		"spec.nodes must be a list (line 9)",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("validation output is missing %q:\n%s", want, err)
		}
	}
	if strings.Contains(err.Error(), "configbundle.") {
		t.Fatalf("validation output exposes a Go type:\n%s", err)
	}
}

func TestConfigValidateReportsOnlyPublicNodePaths(t *testing.T) {
	base := configBundleSource()
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{
			name: "system disk selector",
			source: strings.Replace(base,
				"          byID: /dev/disk/by-id/ata-cp-root",
				"          byID: /dev/disk/by-id/ata-cp-root\n          size: \"5XB\"", 1),
			want: `spec.nodes["cp-1"].install.systemDisk: size "5XB" has unknown unit "XB"`,
		},
		{
			name: "storage selector",
			source: strings.Replace(base, "      install:\n", `      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-data
              partition:
                partUUID: 11111111-2222-3333-4444-555555555555
            filesystem: xfs
      install:
`, 1),
			want: `spec.nodes["cp-1"].storage.volumes[0].selector must set exactly one of disk or partition`,
		},
		{
			name: "sysfs path",
			source: strings.Replace(base, "      install:\n", `      hostConfiguration:
        sysfs:
          - path: relative/path
            value: enabled
      install:
`, 1),
			want: `spec.nodes["cp-1"].hostConfiguration.sysfs[0].path "relative/path" must be a normalized path below /sys`,
		},
		{
			name: "file set notification",
			source: strings.Replace(base, "      install:\n", `      hostConfiguration:
        fileSets:
          service:
            files:
              - path: /etc/example.conf
                content: enabled
            onChange:
              systemd:
                - unit: example.service
                  action: invalid
      install:
`, 1),
			want: `spec.nodes["cp-1"].hostConfiguration.fileSets["service"].onChange.systemd[0].action "invalid" is unsupported`,
		},
		{
			name: "Kubernetes taint",
			source: strings.Replace(base, "      install:\n", `      kubernetes:
        taints:
          - key: dedicated
            effect: RestartAlways
      install:
`, 1),
			want: `spec.nodes["cp-1"].kubernetes.taints[0].effect "RestartAlways" is unsupported`,
		},
		{
			name: "system extension configuration file",
			source: strings.Replace(base, "      install:\n", `      systemExtensions:
        - bundle: registry.example/tools:v1
          configuration:
            files:
              - path: relative.conf
                content: enabled
      install:
`, 1),
			want: `spec.nodes["cp-1"].systemExtensions[0].configuration.files[0].path: "relative.conf" must be absolute`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
			if err := os.WriteFile(sourcePath, []byte(tt.source), 0o644); err != nil {
				t.Fatalf("write source: %v", err)
			}
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"config", "validate", sourcePath}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("run() error = %v, want %q", err, tt.want)
			}
			for _, internal := range []string{"targetDisk", "install.volumes", ".sets[", ".notify.", ".sysfs[0].name", "node.bootstrap"} {
				if strings.Contains(err.Error(), internal) {
					t.Fatalf("run() error exposes internal path %q: %v", internal, err)
				}
			}
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
			}
		})
	}
}

func TestConfigSchemaCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "schema"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	var schema struct {
		ID    string `json:"$id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if schema.ID != "https://katl.dev/schemas/config.katl.dev/v1alpha1/cluster-config.json" || schema.Title != "config.katl.dev/v1alpha1 ClusterConfig" {
		t.Fatalf("schema identity = %#v", schema)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestLoadInventoryPreservesKubernetesBundleSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inventory.yaml")
	bundleRef := "ghcr.io/katl-dev/kubernetes:v1.36.1-katl.1@sha256:" + strings.Repeat("a", 64)
	if err := os.WriteFile(path, []byte(`
controlPlaneEndpoint: api.katl.test:6443
kubernetesVersion: v1.36.1
kubernetesBundle: `+bundleRef+`
nodes:
- name: cp-1
  address: 192.0.2.10
  systemRole: control-plane
  access:
    method: katlc-agent
    user: root
  kubeadmConfig:
    ref: control-plane
    path: /etc/katl/kubeadm/control-plane/config.yaml
    intent: init
`), 0o600); err != nil {
		t.Fatalf("write inventory: %v", err)
	}
	inv, err := loadInventory(path)
	if err != nil {
		t.Fatalf("loadInventory() error = %v", err)
	}
	if inv.KubernetesBundleSource != "https://ghcr.io/v2/katl-dev/kubernetes" || inv.KubernetesBundleRef != bundleRef {
		t.Fatalf("bundle selection = %q %q", inv.KubernetesBundleSource, inv.KubernetesBundleRef)
	}
}

func TestConfigTopologyCommandPrintsResolvedContext(t *testing.T) {
	configPath := writeKatlctlConfig(t, `currentContext: prod
contexts:
- name: prod
  cluster: katl-prod
- name: stage
  cluster: katl-stage
clusters:
- name: katl-prod
  controlPlaneEndpoint: api.prod.test:6443
  nodes:
  - name: cp-1
    managementEndpoint: cp-1.prod.test:9443
    systemRole: control-plane
- name: katl-stage
  nodes:
  - name: stage-cp
    managementEndpoint: stage-cp.test:9443
    systemRole: control-plane
`)
	t.Setenv("KATLCTL_CONFIG", configPath)
	t.Setenv("KATLCTL_CONFIG_DIR", "")

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"context", "show",
		"--context", "stage",
		"--output", "json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var resolved workstation.ResolvedTopology
	if err := json.Unmarshal(stdout.Bytes(), &resolved); err != nil {
		t.Fatalf("decode topology: %v\n%s", err, stdout.String())
	}
	if resolved.Source != workstation.SourceConfigContext || resolved.ContextName != "stage" || resolved.ClusterName != "katl-stage" {
		t.Fatalf("topology = %#v", resolved)
	}
	if len(resolved.Nodes) != 1 || resolved.Nodes[0].Name != "stage-cp" || resolved.Nodes[0].ManagementEndpoint.String() != "stage-cp.test:9443" {
		t.Fatalf("nodes = %#v", resolved.Nodes)
	}
}

func TestClusterBootstrapParsesFlagsAndPrintsNextStep(t *testing.T) {
	inventoryPath := writeInventory(t)
	var got cluster.Request
	var gotDeps cluster.Dependencies
	old := runBootstrap
	runBootstrap = func(_ context.Context, request cluster.Request, deps cluster.Dependencies) (cluster.Result, error) {
		got = request
		gotDeps = deps
		return cluster.Result{
			Plan: inventory.Plan{
				InitNode: "cp-1",
				AddressOverrides: []inventory.AddressOverride{{
					Node:    "worker-1",
					Before:  mustManagement(t, "10.0.0.21"),
					Address: mustManagement(t, "10.0.0.22"),
				}},
				Nodes: []inventory.PlannedNode{{Name: "cp-1"}},
			},
			Phases: []cluster.Phase{
				{Name: "plan", Status: "passed"},
				{Name: "dry-run", Status: "passed"},
			},
			NextStep: "kubectl --kubeconfig out.conf get nodes",
		}, nil
	}
	t.Cleanup(func() { runBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--init-node", "cp-1",
		"--node-address", "worker-1=10.0.0.22",
		"--control-plane-endpoint", "api.override.test:6443",
		"--kubeconfig-out", "out.conf",
		"--overwrite-kubeconfig",
		"--dry-run",
		"--vmtest-transcript-dir", "artifacts/transcripts",
		"--bootstrap-manifest", "01-cni.yaml",
		"--bootstrap-manifest", "02-flux.yaml",
		"--bootstrap-pre-wait", "nodes-ready",
		"--bootstrap-wait", "api-ready",
		"--bootstrap-wait", "resource-exists:kube-system:daemonset/cilium",
		"--bootstrap-wait", "rollout-status:kube-system:daemonset/cilium",
		"--bootstrap-wait", "pods-ready:kube-system:k8s-app=kube-dns",
		"--bootstrap-wait", "condition:kube-system:deployment/cilium-operator:Available",
		"--bootstrap-wait", "nodes-ready",
		"--bootstrap-stable-endpoint", "api.stable.test:6443",
		"--bootstrap-stable-endpoint-before-manifests",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if got.InitNode != "cp-1" || got.ControlPlaneEndpoint.String() != "api.override.test:6443" || got.KubeconfigOut != "out.conf" || !got.OverwriteKubeconfig || !got.DryRun {
		t.Fatalf("request = %#v", got)
	}
	if got.Inventory.Nodes[1].Access.CredentialRef != "" {
		t.Fatalf("inventory = %#v", got.Inventory)
	}
	if got.AddressOverrides["worker-1"].String() != "10.0.0.22" {
		t.Fatalf("address overrides = %#v", got.AddressOverrides)
	}
	if got.Bootstrap.StableEndpoint != "api.stable.test:6443" {
		t.Fatalf("bootstrap stable endpoint = %q", got.Bootstrap.StableEndpoint)
	}
	if !got.Bootstrap.StableEndpointBeforeManifests {
		t.Fatal("bootstrap stable endpoint before manifests = false")
	}
	if len(got.Bootstrap.Manifests) != 2 || got.Bootstrap.Manifests[0].Path != "01-cni.yaml" || got.Bootstrap.Manifests[1].Path != "02-flux.yaml" {
		t.Fatalf("bootstrap manifests = %#v", got.Bootstrap.Manifests)
	}
	wantPreWaits := []cluster.BootstrapWait{
		{Kind: cluster.BootstrapWaitNodesReady},
	}
	if !reflect.DeepEqual(got.Bootstrap.PreWaits, wantPreWaits) {
		t.Fatalf("bootstrap pre-waits = %#v, want %#v", got.Bootstrap.PreWaits, wantPreWaits)
	}
	wantWaits := []cluster.BootstrapWait{
		{Kind: cluster.BootstrapWaitAPIReady},
		{Kind: cluster.BootstrapWaitResourceExists, Namespace: "kube-system", Name: "daemonset/cilium"},
		{Kind: cluster.BootstrapWaitRolloutStatus, Namespace: "kube-system", Name: "daemonset/cilium"},
		{Kind: cluster.BootstrapWaitPodsReady, Namespace: "kube-system", Selector: "k8s-app=kube-dns"},
		{Kind: cluster.BootstrapWaitCondition, Namespace: "kube-system", Name: "deployment/cilium-operator", Condition: "Available"},
		{Kind: cluster.BootstrapWaitNodesReady},
	}
	if !reflect.DeepEqual(got.Bootstrap.Waits, wantWaits) {
		t.Fatalf("bootstrap waits = %#v, want %#v", got.Bootstrap.Waits, wantWaits)
	}
	runner, ok := gotDeps.NodeRunner.(cluster.TransportRunner)
	if !ok {
		t.Fatalf("NodeRunner = %T", gotDeps.NodeRunner)
	}
	transport, ok := runner.Transport.(vmtestAgentTransport)
	if !ok {
		t.Fatalf("Transport = %T", runner.Transport)
	}
	if transport.TranscriptDir != "artifacts/transcripts" {
		t.Fatalf("TranscriptDir = %q", transport.TranscriptDir)
	}
	if _, ok := gotDeps.BootstrapRunner.(cluster.KubectlBootstrapRunner); !ok {
		t.Fatalf("BootstrapRunner = %T", gotDeps.BootstrapRunner)
	}
	out := stdout.String()
	for _, want := range []string{
		"init-node=cp-1",
		"address-override node=worker-1 before=10.0.0.21 after=10.0.0.22",
		"phase=plan status=passed",
		"next: kubectl --kubeconfig out.conf get nodes",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, missing %q", out, want)
		}
	}
}

func TestClusterBootstrapDefaultsKubeconfigAndPrintsProgress(t *testing.T) {
	inventoryPath := writeInventory(t)
	var got cluster.Request
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, request cluster.Request, deps cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		got = request
		deps.Progress(cluster.AgentBootstrapProgress{Node: "cp-1", OperationID: "bootstrap-init-1", Kind: "bootstrap-init", Phase: "kubeadm-init", NextAction: "wait for kubeadm"})
		return cluster.Result{Plan: inventory.Plan{InitNode: "cp-1", Nodes: []inventory.PlannedNode{{Name: "cp-1"}}}, DryRun: true}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--dry-run",
		"--verbose",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if got.KubeconfigOut != "kubeconfig" {
		t.Fatalf("KubeconfigOut = %q, want kubeconfig", got.KubeconfigOut)
	}
	for _, want := range []string{"node=cp-1", "operation=bootstrap-init", "phase=kubeadm-init", "operation-id=bootstrap-init-1", `next="wait for kubeadm"`} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("progress missing %q:\n%s", want, stderr.String())
		}
	}
}

func TestClusterBootstrapDefaultsToAgentBootstrap(t *testing.T) {
	inventoryPath := writeInventory(t)
	var got cluster.Request
	var gotDeps cluster.AgentBootstrapDependencies
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, request cluster.Request, deps cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		got = request
		gotDeps = deps
		return cluster.Result{
			Plan: inventory.Plan{
				InitNode: "cp-1",
				Nodes:    []inventory.PlannedNode{{Name: "cp-1"}},
			},
			Phases:   []cluster.Phase{{Name: "plan", Status: "passed"}},
			NextStep: "katlc agent accepted bootstrap-init",
		}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--init-node", "cp-1",
		"--node-address", "cp-1=cp-1.override.test",
		"--control-plane-endpoint", "api.override.test:6443",
		"--dry-run",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if got.InitNode != "cp-1" || got.ControlPlaneEndpoint.String() != "api.override.test:6443" || !got.DryRun {
		t.Fatalf("request = %#v", got)
	}
	if got.AddressOverrides["cp-1"].String() != "cp-1.override.test" {
		t.Fatalf("address overrides = %#v", got.AddressOverrides)
	}
	connector, ok := gotDeps.Connector.(cluster.TCPAgentConnector)
	if !ok {
		t.Fatalf("Connector = %T", gotDeps.Connector)
	}
	_ = connector
	if gotDeps.Actor != "katlctl cluster bootstrap" {
		t.Fatalf("Actor = %q", gotDeps.Actor)
	}
	if !strings.Contains(stdout.String(), "next: katlc agent accepted bootstrap-init") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestClusterBootstrapJoinsFreshWorkerWithoutInit(t *testing.T) {
	inventoryPath := writeInventory(t)
	oldJoin := runAgentWorkerJoin
	oldBootstrap := runAgentBootstrap
	calledBootstrap := false
	runAgentBootstrap = func(context.Context, cluster.Request, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		calledBootstrap = true
		return cluster.Result{}, nil
	}
	var gotWorker string
	runAgentWorkerJoin = func(_ context.Context, request cluster.Request, worker string, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		gotWorker = worker
		return cluster.Result{Plan: inventory.Plan{InitNode: request.InitNode}, Phases: []cluster.Phase{{Name: "worker-join", Node: worker, Status: "passed"}}}, nil
	}
	t.Cleanup(func() {
		runAgentWorkerJoin = oldJoin
		runAgentBootstrap = oldBootstrap
	})
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"cluster", "bootstrap", "--inventory", inventoryPath, "--init-node", "cp-1", "--join-worker", "worker-1"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if gotWorker != "worker-1" || calledBootstrap {
		t.Fatalf("worker = %q, full bootstrap called = %v", gotWorker, calledBootstrap)
	}
	if !strings.Contains(stdout.String(), "phase=worker-join node=worker-1 status=passed") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestClusterBootstrapReturnsAgentBootstrapError(t *testing.T) {
	inventoryPath := writeInventory(t)
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, _ cluster.Request, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		return cluster.Result{
			Plan: inventory.Plan{
				InitNode: "cp-1",
				Nodes:    []inventory.PlannedNode{{Name: "cp-1"}},
			},
			Phases: []cluster.Phase{
				{Name: "plan", Status: "passed"},
				{Name: "readiness", Status: "failed"},
			},
		}, errors.New("cp-1 katlc-agent: operation lock is held")
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--init-node", "cp-1",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "operation lock is held") {
		t.Fatalf("run() error = %v, want agent bootstrap error", err)
	}
	if !strings.Contains(stdout.String(), "phase=readiness status=failed") {
		t.Fatalf("stdout = %q, want failed readiness phase", stdout.String())
	}
}

func TestClusterBootstrapNamesOverwriteWhenKubeconfigExists(t *testing.T) {
	inventoryPath := writeInventory(t)
	oldBootstrap, oldJoin := runAgentBootstrap, runAgentWorkerJoin
	exists := func() (cluster.Result, error) {
		return cluster.Result{Phases: []cluster.Phase{{Name: "kubeconfig", Status: "failed"}}}, kubeconfig.ErrExists
	}
	runAgentBootstrap = func(context.Context, cluster.Request, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		return exists()
	}
	runAgentWorkerJoin = func(context.Context, cluster.Request, string, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		return exists()
	}
	t.Cleanup(func() { runAgentBootstrap, runAgentWorkerJoin = oldBootstrap, oldJoin })

	for name, extra := range map[string][]string{
		"bootstrap":   nil,
		"join worker": {"--join-worker", "worker-1"},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"cluster", "bootstrap", "--inventory", inventoryPath, "--init-node", "cp-1", "--kubeconfig-out", "ops.conf"}, extra...)
			err := run(context.Background(), args, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "--overwrite-kubeconfig") || !strings.Contains(err.Error(), "ops.conf") {
				t.Fatalf("run() error = %v, want the flag that replaces ops.conf", err)
			}
		})
	}
}

func TestClusterBootstrapRequiresInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"cluster", "bootstrap"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--config is required") {
		t.Fatalf("run() error = %v, want input error", err)
	}
}

func TestClusterBootstrapCompilesSourceInventory(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var got cluster.Request
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, request cluster.Request, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		got = request
		return cluster.Result{Plan: inventory.Plan{InitNode: request.InitNode}}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap", "--config", sourcePath,
		"--init-node", "cp-1",
		"--dry-run",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if got.Inventory.ControlPlaneEndpoint.String() != "api.katl.test:6443" || got.Inventory.KubernetesVersion != "v1.36.1" || len(got.Inventory.Nodes) != 1 {
		t.Fatalf("source inventory = %#v", got.Inventory)
	}
}

func TestClusterBootstrapUsesConfigBundleInventory(t *testing.T) {
	bundlePath, _ := writeConfigBundle(t)
	var got cluster.Request
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, request cluster.Request, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		got = request
		return cluster.Result{Plan: inventory.Plan{InitNode: request.InitNode}}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--config", bundlePath,
		"--init-node", "cp-1",
		"--dry-run",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if got.Inventory.ControlPlaneEndpoint.String() != "api.katl.test:6443" || got.Inventory.KubernetesVersion != "v1.36.1" || len(got.Inventory.Nodes) != 1 {
		t.Fatalf("bundle inventory = %#v", got.Inventory)
	}
	if got.Inventory.KubernetesBundleRef == "" || got.Inventory.Nodes[0].Access.CredentialRef != "" {
		t.Fatalf("bundle selection = %#v", got.Inventory)
	}
}

func TestClusterBootstrapRejectsConfigBundleConflicts(t *testing.T) {
	bundlePath, _ := writeConfigBundle(t)
	inventoryPath := writeInventory(t)
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "inventory", args: []string{"--config", bundlePath, "--inventory", inventoryPath}, want: "exactly one"},
		{name: "Kubernetes", args: []string{"--config", bundlePath, "--kubernetes-bundle", "ghcr.io/katl-dev/kubernetes:v1.36.1-katl.2"}, want: "conflicts with the selection embedded"},
		{name: "endpoint", args: []string{"--config", bundlePath, "--control-plane-endpoint", "other.test:6443"}, want: "conflicts with the endpoint embedded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"cluster", "bootstrap"}, tt.args...)
			err := run(context.Background(), args, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("run() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestClusterBootstrapRejectsInvalidBootstrapWait(t *testing.T) {
	inventoryPath := writeInventory(t)
	old := runAgentBootstrap
	runAgentBootstrap = func(context.Context, cluster.Request, cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		t.Fatal("runAgentBootstrap should not be called for invalid bootstrap wait")
		return cluster.Result{}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--bootstrap-wait", "condition:kube-system:deployment/cilium:",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "bootstrap wait condition") {
		t.Fatalf("run() error = %v, want wait validation failure", err)
	}

	err = run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--bootstrap-wait", "resource-exists:pods",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "target must be kind/name") {
		t.Fatalf("run() error = %v, want kind/name validation failure", err)
	}

	err = run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--bootstrap-wait", "pods-ready:kube-system:app = coredns",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "bootstrap wait pods-ready") {
		t.Fatalf("run() error = %v, want selector validation failure", err)
	}
}

func TestClusterBootstrapAllowsPreManifestStableEndpointFromInventory(t *testing.T) {
	inventoryPath := filepath.Join(t.TempDir(), "cluster.yaml")
	data := `controlPlaneEndpoint: api.katl.test:6443
kubernetesVersion: v1.36.1
bootstrap:
  stableEndpoint: api.inventory.test:6443
nodes:
- name: cp-1
  address: 10.0.0.11
  systemRole: control-plane
  access:
    method: agent
  kubeadmConfig:
    ref: control-plane
    path: /etc/katl/kubeadm/control-plane/config.yaml
    intent: control-plane
  kubernetesVersion: v1.36.1
`
	if err := os.WriteFile(inventoryPath, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	var got cluster.Request
	old := runAgentBootstrap
	runAgentBootstrap = func(_ context.Context, request cluster.Request, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		got = request
		return cluster.Result{}, nil
	}
	t.Cleanup(func() { runAgentBootstrap = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "bootstrap",
		"--inventory", inventoryPath,
		"--bootstrap-stable-endpoint-before-manifests",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if got.Bootstrap.StableEndpoint != "" {
		t.Fatalf("request bootstrap stable endpoint = %q, want CLI unset", got.Bootstrap.StableEndpoint)
	}
	if !got.Bootstrap.StableEndpointBeforeManifests {
		t.Fatal("request bootstrap stable endpoint before manifests = false")
	}
	if got.Inventory.Bootstrap == nil || got.Inventory.Bootstrap.StableEndpoint != "api.inventory.test:6443" {
		t.Fatalf("inventory bootstrap = %#v", got.Inventory.Bootstrap)
	}
}

func TestWipeCommandsExplainConsequenceWithoutConfirmationCeremony(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"node", "wipe", "--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "must boot installer media or PXE") {
		t.Fatalf("stdout = %q, want reinstall consequence", out)
	}
	if strings.Contains(out, "acknowledge") || strings.Contains(out, "confirm-destructive") {
		t.Fatalf("stdout = %q, want no confirmation ceremony", out)
	}
}

func TestWipeCommandsUseAgentCompatibleTimeout(t *testing.T) {
	for name, command := range map[string]*cobra.Command{
		"cluster": newWipeClusterCommand(context.Background(), io.Discard, io.Discard, "katlctl cluster wipe"),
		"node":    newWipeNodeCommand(context.Background(), io.Discard, io.Discard, "katlctl node wipe"),
	} {
		if got := command.Flags().Lookup("timeout").DefValue; got != defaultWipeTimeout.String() {
			t.Fatalf("%s wipe timeout = %q, want %q", name, got, defaultWipeTimeout)
		}
	}
	err := runWipeClusterOptions(context.Background(), wipeClusterOptions{timeout: 25*time.Minute + time.Second, output: "text"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "must not exceed 25m") {
		t.Fatalf("oversized wipe timeout error = %v", err)
	}
}

func TestWipeClusterRefusesPartialTargetWithoutOverride(t *testing.T) {
	inventoryPath := writeInventory(t)
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "wipe",
		"--output", "json",
		"--inventory", inventoryPath,
		"--node", "cp-1",
		"--client-request-id", "wipe-req",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "partial cluster wipe requires --allow-partial-cluster") {
		t.Fatalf("run() error = %v, want partial target refusal", err)
	}
	var report wipeClusterReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if !report.PartialCluster || len(report.Targets) != 1 || report.Targets[0].Name != "cp-1" {
		t.Fatalf("report targets = %#v", report)
	}
	if len(report.Refusals) != 1 || !strings.Contains(report.Refusals[0], "partial cluster wipe") {
		t.Fatalf("report refusals = %#v", report.Refusals)
	}
}

func TestWipeClusterPlanPrintsNodeLocalOperations(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"cp-1":     readyWipeClusterClient("cp-machine"),
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	old := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	t.Cleanup(func() { newWipeClusterConnector = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "wipe",
		"--output", "json",
		"--inventory", inventoryPath,
		"--all",
		"--plan",
		"--client-request-id", "wipe-req",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeClusterReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if !report.Plan || report.PartialCluster {
		t.Fatalf("report flags = %#v", report)
	}
	if len(report.Targets) != 2 || len(report.NodeLocalOperations) != 2 {
		t.Fatalf("report targets/operations = %#v", report)
	}
	if report.NodeLocalOperations[0].OperationKind != wipeClusterOperationKind || !report.NodeLocalOperations[0].DiscardClusterIdentity {
		t.Fatalf("node-local operation = %#v", report.NodeLocalOperations[0])
	}
	for name, client := range connector.clients {
		if client.submitRequest != nil {
			t.Fatalf("%s submit request = %+v, want nil for plan", name, client.submitRequest)
		}
	}
}

func TestWipeClusterPlanAcceptsClusterConfig(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"cp-1": readyWipeClusterClient("machine-cp-1"),
	})
	old := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector { return connector }
	t.Cleanup(func() { newWipeClusterConnector = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "wipe", "--config", sourcePath,
		"--output", "json",
		"--all",
		"--plan",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeClusterReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if !report.Plan || len(report.Targets) != 1 || report.Targets[0].Name != "cp-1" {
		t.Fatalf("report = %#v", report)
	}
}

func TestWipeClusterUsesEnrolledContextWithoutSource(t *testing.T) {
	configPath := writeKatlctlConfig(t, `currentContext: lab
contexts:
- name: lab
  cluster: katl-lab
clusters:
- name: katl-lab
  controlPlaneEndpoint: api.lab.test:6443
  nodes:
  - name: cp-1
    managementEndpoint: 192.0.2.11:9443
    systemRole: control-plane
    enrollmentID: enrollment-cp-1
    machineID: cp-machine
  - name: worker-1
    managementEndpoint: 192.0.2.21:9443
    systemRole: worker
    enrollmentID: enrollment-worker-1
    machineID: worker-machine
`)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"cp-1":     readyWipeClusterClient("cp-machine"),
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector { return connector }
	t.Cleanup(func() { newWipeClusterConnector = oldConnector })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "wipe",
		"--output", "json",
		"--context-file", configPath,
		"--all",
		"--plan",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeClusterReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if len(report.Targets) != 2 || report.PartialCluster {
		t.Fatalf("report = %#v", report)
	}
}

func TestWipeClusterSubmitsDestructiveResetToAllNodes(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"cp-1":     readyWipeClusterClient("cp-machine"),
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	old := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	t.Cleanup(func() { newWipeClusterConnector = old })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"cluster", "wipe",
		"--output", "json",
		"--inventory", inventoryPath,
		"--all",
		"--client-request-id", "wipe-req",
		"--timeout", "10m",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeClusterReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if len(report.Nodes) != 2 {
		t.Fatalf("report nodes = %#v", report.Nodes)
	}
	for name, client := range connector.clients {
		if client.submitRequest == nil {
			t.Fatalf("%s submit request = nil", name)
		}
		req := client.submitRequest
		if req.OperationKind != wipeClusterOperationKind || req.ClientRequestId != "wipe-req" || req.Actor != "katlctl cluster wipe" || req.OperationTimeout != (10*time.Minute).String() {
			t.Fatalf("%s submit request = %+v", name, req)
		}
		reset := req.GetDestructiveReset()
		if reset == nil || reset.InventoryNodeName != name || reset.ResetScope != "cluster" || reset.TargetGenerationId != "" || !reset.DiscardClusterIdentity {
			t.Fatalf("%s destructive reset = %+v", name, reset)
		}
		if !reflect.DeepEqual(reset.WipeSurfaces, []string{"katlos-boot-artifacts", "disk-boot-path"}) {
			t.Fatalf("%s wipe surfaces = %#v", name, reset.WipeSurfaces)
		}
	}
	for _, node := range report.Nodes {
		if !node.Accepted || node.OperationKind != wipeClusterOperationKind || node.OperationID != "" || !node.Terminal || node.Result != "succeeded" {
			t.Fatalf("node result = %#v", node)
		}
	}
}

func TestWipeNodeRequiresExactlyOneTarget(t *testing.T) {
	inventoryPath := writeInventory(t)
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe",
		"--inventory", inventoryPath,
		"--client-request-id", "wipe-node-req",
		"--kubeconfig", "admin.conf",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "NODE or --node is required") {
		t.Fatalf("missing wipe target error = %v", err)
	}
}

func TestNodeWipeSubmitsWithNodeActor(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "worker-1",
		"--output", "json",
		"--inventory", inventoryPath,
		"--kubeconfig", "admin.conf",
		"--client-request-id", "cluster-wipe-node-req",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	req := connector.clients["worker-1"].submitRequest
	if req == nil {
		t.Fatal("submit request = nil")
	}
	reset := req.GetDestructiveReset()
	if req.Actor != "katlctl node wipe" || reset == nil || reset.ResetScope != "node" {
		t.Fatalf("submit request = %+v reset=%+v", req, reset)
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.Command != "katlctl node wipe" {
		t.Fatalf("report command = %q", report.Command)
	}
}

func TestWipeNodePlanPrintsUnknownKubernetesCleanupWithoutKubeconfig(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "worker-1",
		"--output", "json",
		"--inventory", inventoryPath,
		"--plan",
		"--client-request-id", "wipe-node-req",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if !report.Plan || report.Kind != "WipeNodeReport" || report.Command != "katlctl node wipe" {
		t.Fatalf("report identity = %#v", report)
	}
	if report.KubernetesCleanup != "unknown" {
		t.Fatalf("kubernetes cleanup = %q, want unknown", report.KubernetesCleanup)
	}
	if len(report.NodeLocalOperations) != 1 || report.NodeLocalOperations[0].ResetScope != "node" {
		t.Fatalf("node local operations = %#v", report.NodeLocalOperations)
	}
	if len(kubectl.calls) != 0 {
		t.Fatalf("kubectl calls = %#v, want none for plan without kubeconfig", kubectl.calls)
	}
}

func TestWipeNodeAllowsNotConfiguredControlPlaneFromMultiControlPlaneConfig(t *testing.T) {
	configPath := writeMultiControlPlaneClusterConfig(t)
	client := readyWipeClusterClient("cp-machine")
	client.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "not-configured"}
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{"cp-1": client})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector { return connector }
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "cp-1",
		"--output", "json",
		"--config", configPath,
		"--client-request-id", "wipe-pre-bootstrap-cp",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.KubernetesCleanup != "not-needed" || len(report.Targets) != 1 || report.Targets[0].SystemRole != string(inventory.RoleControlPlane) {
		t.Fatalf("report = %#v", report)
	}
	if len(kubectl.calls) != 0 {
		t.Fatalf("kubectl calls = %#v, want no Kubernetes cleanup before bootstrap", kubectl.calls)
	}
	request := client.submitRequest
	if request == nil || request.ClientRequestId != "wipe-pre-bootstrap-cp" {
		t.Fatalf("submit request = %+v", request)
	}
	reset := request.GetDestructiveReset()
	if reset == nil || reset.ResetScope != "node" || reset.InventoryNodeName != "cp-1" {
		t.Fatalf("destructive reset = %+v", reset)
	}
}

func TestWipeNodeUsesEnrolledContextWithoutClusterSource(t *testing.T) {
	configPath := writeKatlctlConfig(t, `currentContext: lab
contexts:
- name: lab
  cluster: katl-lab
clusters:
- name: katl-lab
  controlPlaneEndpoint: api.lab.test:6443
  nodes:
  - name: cp-1
    managementEndpoint: 192.0.2.11:9443
    systemRole: control-plane
    enrollmentID: enrollment-cp-1
    machineID: cp-machine
  - name: worker-1
    managementEndpoint: 192.0.2.21:9443
    systemRole: worker
    enrollmentID: enrollment-worker-1
    machineID: worker-machine
`)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector { return connector }
	t.Cleanup(func() { newWipeClusterConnector = oldConnector })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "worker-1",
		"--output", "json",
		"--context-file", configPath,
		"--plan",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if len(report.Targets) != 1 || report.Targets[0].Name != "worker-1" || report.Targets[0].Address != "192.0.2.21" {
		t.Fatalf("targets = %#v", report.Targets)
	}
}

func TestWipeNodeSubmitsAfterKubernetesCleanup(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "worker-1",
		"--output", "json",
		"--inventory", inventoryPath,
		"--kubeconfig", "admin.conf",
		"--client-request-id", "wipe-node-req",
		"--timeout", "7m",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.KubernetesCleanup != "succeeded" || len(report.KubernetesDiagnostics) != 0 {
		t.Fatalf("kubernetes cleanup = %q diagnostics %#v", report.KubernetesCleanup, report.KubernetesDiagnostics)
	}
	wantCalls := [][]string{
		{"kubectl", "--kubeconfig", "admin.conf", "cordon", "worker-1"},
		{"kubectl", "--kubeconfig", "admin.conf", "drain", "worker-1", "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout=7m0s"},
		{"kubectl", "--kubeconfig", "admin.conf", "delete", "node", "worker-1", "--ignore-not-found=true"},
	}
	if !reflect.DeepEqual(kubectl.calls, wantCalls) {
		t.Fatalf("kubectl calls = %#v, want %#v", kubectl.calls, wantCalls)
	}
	req := connector.clients["worker-1"].submitRequest
	if req == nil {
		t.Fatal("submit request = nil")
	}
	reset := req.GetDestructiveReset()
	if reset == nil || reset.ResetScope != "node" || reset.InventoryNodeName != "worker-1" || !reset.DiscardClusterIdentity {
		t.Fatalf("destructive reset = %+v", reset)
	}
	if req.OperationKind != wipeClusterOperationKind || req.ClientRequestId != "wipe-node-req" || req.OperationTimeout != (7*time.Minute).String() {
		t.Fatalf("submit request = %+v", req)
	}
}

func TestWipeNodeReportsRecoveryRequiredBeforeLocalReset(t *testing.T) {
	inventoryPath := writeInventory(t)
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"worker-1": readyWipeClusterClient("worker-machine"),
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{results: []readiness.CommandResult{
		{ExitStatus: 0},
		{ExitStatus: 1, Stderr: "drain timed out with token abcdef.abcdefghijklmnop"},
		{ExitStatus: 1, Stderr: "delete failed with Bearer secret-token"},
	}}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "worker-1",
		"--output", "json",
		"--inventory", inventoryPath,
		"--kubeconfig", "admin.conf",
		"--client-request-id", "wipe-node-req",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "Kubernetes cleanup failed") {
		t.Fatalf("run() error = %v, want Kubernetes cleanup failure", err)
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.KubernetesCleanup != "recovery-required" {
		t.Fatalf("kubernetes cleanup = %q, want recovery-required", report.KubernetesCleanup)
	}
	diagnostics := strings.Join(report.KubernetesDiagnostics, "\n")
	if !strings.Contains(diagnostics, "[REDACTED BOOTSTRAP TOKEN]") || !strings.Contains(diagnostics, "Bearer [REDACTED]") {
		t.Fatalf("diagnostics were not redacted: %#v", report.KubernetesDiagnostics)
	}
	if connector.clients["worker-1"].submitRequest != nil {
		t.Fatalf("submit request = %+v, want nil", connector.clients["worker-1"].submitRequest)
	}
}

func TestWipeNodeRefusesControlPlaneWithoutSurvivingCoordinator(t *testing.T) {
	inventoryPath := writeInventory(t)
	client := readyWipeClusterClient("cp-machine")
	client.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: "control-plane"}
	connector := newFakeWipeClusterConnector(map[string]*fakeKatlcAgentClient{
		"cp-1": client,
	})
	oldConnector := newWipeClusterConnector
	newWipeClusterConnector = func() cluster.AgentConnector {
		return connector
	}
	oldKubectl := operatorKubectlRunner
	kubectl := &fakeKubectlRunner{}
	operatorKubectlRunner = kubectl
	t.Cleanup(func() {
		newWipeClusterConnector = oldConnector
		operatorKubectlRunner = oldKubectl
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "wipe", "cp-1",
		"--output", "json",
		"--inventory", inventoryPath,
		"--kubeconfig", "admin.conf",
		"--client-request-id", "wipe-node-req",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "last control plane") {
		t.Fatalf("run() error = %v, want last control plane refusal", err)
	}
	var report wipeNodeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.EtcdCleanup != "refused" || len(report.Refusals) != 0 || strings.Contains(err.Error(), "etcd cleanup preflight") {
		t.Fatalf("report = %#v", report)
	}
	if len(kubectl.calls) != 0 {
		t.Fatalf("kubectl calls = %#v, want none before control-plane refusal", kubectl.calls)
	}
	if connector.clients["cp-1"].submitRequest != nil {
		t.Fatalf("submit request = %+v, want nil", connector.clients["cp-1"].submitRequest)
	}
}

func TestWipeTextLabelsRefusedNodes(t *testing.T) {
	report := wipeClusterReport{
		Plan:    true,
		Targets: []wipeClusterTarget{{Name: "cp-1", SystemRole: string(inventory.RoleControlPlane), Address: "192.0.2.11"}},
		Nodes:   []wipeClusterNodeResult{{Node: "cp-1", Result: "refused", Diagnostics: []string{"operation lock is held"}}},
		Refusals: []string{
			"node-local preflight failed for: cp-1",
		},
	}
	var stdout bytes.Buffer
	if err := printWipeText(&stdout, report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "cp-1") || !strings.Contains(stdout.String(), "refused") || !strings.Contains(stdout.String(), "operation lock is held") || strings.Contains(stdout.String(), "planned") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestWipeTextReportsSubmissionFailures(t *testing.T) {
	report := wipeClusterReport{
		Targets: []wipeClusterTarget{{Name: "cp-1", SystemRole: string(inventory.RoleControlPlane), Address: "192.0.2.11"}},
		Nodes: []wipeClusterNodeResult{{
			Node:        "cp-1",
			Diagnostics: []string{"operationTimeout must not exceed 25m0s"},
		}},
	}
	var stdout bytes.Buffer
	if err := printWipeText(&stdout, report); err != nil {
		t.Fatal(err)
	}
	if output := stdout.String(); !strings.Contains(output, "failed") || !strings.Contains(output, "cp-1: operationTimeout must not exceed 25m0s") || strings.Contains(output, "planned") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestWipeTextReportsTheInstallerHandoffNextStep(t *testing.T) {
	report := wipeClusterReport{
		Targets:    []wipeClusterTarget{{Name: "cp-1", SystemRole: string(inventory.RoleControlPlane), Address: "192.0.2.11"}},
		Nodes:      []wipeClusterNodeResult{{Node: "cp-1", Accepted: true, Terminal: true, Result: operation.ResultSucceeded}},
		NextAction: wipeNextAction(false),
	}
	var stdout bytes.Buffer
	if err := printWipeText(&stdout, report); err != nil {
		t.Fatal(err)
	}
	if output := stdout.String(); !strings.Contains(output, "Next: each wiped node is powering off; select installer media or PXE, then start it to reinstall") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestWipeNoWaitNextActionDescribesAutomaticPoweroff(t *testing.T) {
	next := wipeNextAction(true)
	if !strings.Contains(next, "destructive reset to succeed and power off its node") ||
		!strings.Contains(next, "select installer media or PXE and start each node") ||
		strings.Contains(next, "reboot") {
		t.Fatalf("no-wait next action = %q", next)
	}
}

func TestConfigApplyStatusReportsActiveAndNextBootJSON(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyFixture(t, root, configApplyFixture{
		GenerationID:       "2026.06.05-002",
		PreviousGeneration: "2026.06.05-001",
		Mode:               generation.ApplyModeLive,
		Phase:              generation.ConfigApplyPhaseActive,
		Domains:            []string{"host-configuration", "tmpfiles"},
	})
	writeConfigApplyFixture(t, root, configApplyFixture{
		GenerationID:       "2026.06.05-003",
		PreviousGeneration: "2026.06.05-002",
		Mode:               generation.ApplyModeNextBoot,
		Phase:              generation.ConfigApplyPhaseNextBoot,
		Domains:            []string{"node-identity"},
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply", "status",
		"--root", root,
		"--active-generation", "2026.06.05-002",
		"--next-boot-generation", "2026.06.05-003",
		"--output", "json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	var report configApplyReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.ActiveGenerationID != "2026.06.05-002" || report.NextBootGenerationID != "2026.06.05-003" {
		t.Fatalf("report ids = %#v", report)
	}
	if report.Active == nil || report.Active.Phase != generation.ConfigApplyPhaseActive || strings.Join(report.Active.ChangedDomains, ",") != "host-configuration,tmpfiles" {
		t.Fatalf("active report = %#v", report.Active)
	}
	if report.NextBoot == nil || report.NextBoot.Phase != generation.ConfigApplyPhaseNextBoot || report.NextBoot.AcceptedApplyMode != generation.ApplyModeNextBoot {
		t.Fatalf("next-boot report = %#v", report.NextBoot)
	}
}

func TestConfigApplySubmitsStageGenerationToAgent(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus:     enrolledNodeAStatus(),
		validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeNextBoot},
		stageAccepted: &agentapi.OperationAccepted{
			OperationId:   "generation-stage-01",
			OperationKind: "generation-stage",
			RequestDigest: strings.Repeat("a", 64),
		},
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "node-a.example.test:9443" {
			t.Fatalf("dial endpoint=%q", endpoint)
		}
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply",
		"--context-file", contextPath,
		"--endpoint", "node-a.example.test:9443",
		"--config", configPath,
		"--mode", generation.ApplyModeNextBoot,
		"--candidate-generation", "generation-1",
		"--client-request-id", "req-stage",
		"--output", "json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if fake.stageRequest == nil || fake.stageRequest.CandidateGenerationId != "generation-1" || fake.stageRequest.ClientRequestId != "req-stage" || fake.stageRequest.Actor != "katlctl node apply" {
		t.Fatalf("stage request = %+v", fake.stageRequest)
	}
	assertSuccessfulMutationOutput(t, stdout.Bytes())
}

func TestHostUpgradeVersionStagesRebootsAndVerifiesHealth(t *testing.T) {
	fake := &fakeKatlcAgentClient{
		upgradePreview: &agentapi.HostUpgradePreview{
			ImageSha256:    strings.Repeat("b", 64),
			ImageSizeBytes: 4096,
		},
		nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", AgentStartId: "before", CurrentGenerationId: "generation-current", BootHealthState: "healthy", SupportedOperationKinds: []string{"host-upgrade-v2"}, Kubernetes: &agentapi.KubernetesStatus{State: "not-configured"}},
		generation:      &agentapi.Generation{GenerationId: "generation-current", Sysexts: []*agentapi.ExtensionRef{{Name: "kubernetes", Architecture: "x86_64"}}},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "host-upgrade-01", OperationKind: "host-upgrade"},
		operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "arm-trial-boot"},
	}
	fake.onSubmit = func(request *agentapi.SubmitOperationRequest) {
		if !request.DryRun {
			fake.nodeStatus.CurrentGenerationId = request.GetHostUpgrade().GetCandidateGenerationId()
		}
	}
	fake.onReboot = func(req *agentapi.RebootRequest) {
		fake.nodeStatus.AgentStartId = "after"
		fake.nodeStatus.CurrentGenerationId = req.TargetGenerationId
		fake.generation = &agentapi.Generation{GenerationId: req.TargetGenerationId, CommitState: generation.CommitStateCommitted, BootState: generation.BootStateGood, HealthState: generation.HealthStateHealthy}
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("dial endpoint = %q", endpoint)
		}
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "v2026.7.0-alpha.9", "--config", writeClusterConfig(t), "--timeout", "1m", "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if fake.submitRequest.OperationKind != "host-upgrade-v2" || fake.submitRequest.Kind != "SubmitOperationRequest" {
		t.Fatalf("upgrade request kind = %q, operation kind = %q", fake.submitRequest.Kind, fake.submitRequest.OperationKind)
	}
	request := fake.submitRequest.GetHostUpgrade()
	if request.GetImageUrl() != "https://github.com/katl-dev/katl/releases/download/v2026.7.0-alpha.9/katlos-upgrade-2026.7.0-alpha.9-x86_64.squashfs" || !strings.HasPrefix(request.GetCandidateGenerationId(), "katlos-2026.7.0-alpha.9-") {
		t.Fatalf("host upgrade request = %#v", request)
	}
	if len(fake.rebootRequests) != 1 || fake.rebootRequests[0].GetExpectedCurrentGenerationId() != request.GetCandidateGenerationId() {
		t.Fatalf("reboot requests = %#v, want candidate generation precondition %q", fake.rebootRequests, request.GetCandidateGenerationId())
	}
	var report hostUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Result != operation.ResultSucceeded || !report.Rebooted || report.BootHealth != generation.HealthStateHealthy || report.Kubernetes != "not-configured" {
		t.Fatalf("report = %#v", report)
	}
}

func TestHostUpgradeReportsObservedRebootOutcomes(t *testing.T) {
	previousPollInterval := upgradeRebootPollInterval
	upgradeRebootPollInterval = time.Millisecond
	t.Cleanup(func() { upgradeRebootPollInterval = previousPollInterval })

	t.Run("healthy OS and waiting Kubernetes", func(t *testing.T) {
		fake := readyHostUpgradeClient()
		fake.nodeStatus.Kubernetes = readyWorkerKubernetesStatus()
		fake.onReboot = func(request *agentapi.RebootRequest) {
			fake.nodeStatus.AgentStartId = "after"
			fake.nodeStatus.CurrentGenerationId = request.TargetGenerationId
			fake.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{
				State:         "waiting-for-node",
				Role:          "worker",
				KubeletActive: true,
				FailureReason: "Kubernetes node cp-1 is not Ready",
			}
			fake.generation = &agentapi.Generation{
				GenerationId: request.TargetGenerationId,
				CommitState:  generation.CommitStateCommitted,
				BootState:    generation.BootStateGood,
				HealthState:  generation.HealthStateHealthy,
			}
		}
		installKatlcDial(t, nil, fake)

		var stdout bytes.Buffer
		err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "50ms", "--output", "json"}, &stdout, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "did not recover Kubernetes") {
			t.Fatalf("run() error = %v", err)
		}
		var report hostUpgradeReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Result != "failed" || !report.Rebooted || report.BootHealth != "healthy" || report.Kubernetes != "waiting-for-node" {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("rejected boot", func(t *testing.T) {
		fake := readyHostUpgradeClient()
		fake.nodeStatus.Kubernetes = readyWorkerKubernetesStatus()
		fake.onReboot = func(request *agentapi.RebootRequest) {
			fake.nodeStatus.AgentStartId = "after"
			fake.nodeStatus.CurrentGenerationId = "generation-current"
			fake.generation = &agentapi.Generation{
				GenerationId: request.TargetGenerationId,
				BootState:    generation.BootStateFailed,
				HealthState:  generation.HealthStateUnhealthy,
			}
		}
		installKatlcDial(t, nil, fake)

		var stdout bytes.Buffer
		err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "1s"}, &stdout, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "rejected generation") {
			t.Fatalf("run() error = %v", err)
		}
		for _, want := range []string{"upgrade result: failed", "health failed", "Kubernetes ready"} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("stdout = %q, want %q", stdout.String(), want)
			}
		}
	})

	t.Run("unreachable outcome", func(t *testing.T) {
		fake := readyHostUpgradeClient()
		rebooted := false
		fake.onReboot = func(*agentapi.RebootRequest) { rebooted = true }
		oldDial := dialKatlcAgent
		dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
			if rebooted {
				return katlcAgentConnection{}, errors.New("node is unreachable")
			}
			return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
		}
		t.Cleanup(func() { dialKatlcAgent = oldDial })

		var stdout bytes.Buffer
		err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "50ms", "--output", "json"}, &stdout, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "did not return healthy") {
			t.Fatalf("run() error = %v", err)
		}
		var report hostUpgradeReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Result != "failed" || !report.Rebooted || report.BootHealth != "unknown" || report.Kubernetes != "unknown" {
			t.Fatalf("report = %#v", report)
		}
	})

	t.Run("unreadable current boot", func(t *testing.T) {
		const diagnostic = "cannot read boot health for this boot from systemd"
		fake := readyHostUpgradeClient()
		fake.onReboot = func(request *agentapi.RebootRequest) {
			fake.nodeStatus.AgentStartId = "after"
			fake.nodeStatus.CurrentGenerationId = request.TargetGenerationId
			fake.nodeStatus.BootHealthState = bootHealthUnknown
			fake.nodeStatus.BootHealthDiagnostic = diagnostic
			fake.generation = &agentapi.Generation{
				GenerationId: request.TargetGenerationId,
				HealthState:  generation.HealthStateUnhealthy,
			}
		}
		installKatlcDial(t, nil, fake)

		var stdout bytes.Buffer
		err := run(t.Context(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "50ms", "--output", "json"}, &stdout, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("upgrade error = %v, want timeout with %q", err, diagnostic)
		}
		var report hostUpgradeReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if !report.Rebooted || report.BootHealth != bootHealthUnknown || report.BootHealthDiagnostic != diagnostic {
			t.Fatalf("unreadable current boot report = %+v", report)
		}
	})

	t.Run("target keeps running with required link down", func(t *testing.T) {
		const diagnostic = "systemd-networkd reports required link enp1s0 not online (kernel carrier: down)"
		fake := readyHostUpgradeClient()
		fake.onReboot = func(request *agentapi.RebootRequest) {
			fake.nodeStatus.AgentStartId = "after"
			fake.nodeStatus.CurrentGenerationId = request.TargetGenerationId
			fake.nodeStatus.BootHealthState = bootHealthUnhealthy
			fake.nodeStatus.BootHealthDiagnostic = diagnostic
			fake.generation = &agentapi.Generation{
				GenerationId: request.TargetGenerationId,
				CommitState:  generation.CommitStateCommitted,
				BootState:    generation.BootStateGood,
				HealthState:  generation.HealthStateHealthy,
			}
		}
		installKatlcDial(t, nil, fake)

		var stdout bytes.Buffer
		err := run(t.Context(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "50ms", "--output", "json"}, &stdout, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("upgrade error = %v, want timeout with %q", err, diagnostic)
		}
		var report hostUpgradeReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Result != "failed" || !report.Rebooted || report.BootHealth != "unhealthy" || report.BootHealthDiagnostic != diagnostic {
			t.Fatalf("unhealthy current boot report = %+v", report)
		}
	})
}

func readyWorkerKubernetesStatus() *agentapi.KubernetesStatus {
	return &agentapi.KubernetesStatus{
		State:                       "ready",
		Role:                        "worker",
		NodeName:                    "cp-1",
		KubeletActive:               true,
		NodeReady:                   true,
		ControlPlaneComponentsReady: true,
	}
}

func TestHostUpgradePlanUsesLegacyRequestForOlderNode(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.nodeStatus.SupportedOperationKinds = []string{"host-upgrade"}
	fake.submitError = func(request *agentapi.SubmitOperationRequest) error {
		if request.Kind == "HostUpgradeRequestV2" {
			return grpcstatus.Error(codes.InvalidArgument, `kind must be "SubmitOperationRequest"`)
		}
		return nil
	}
	installKatlcDial(t, func(string) {}, fake)

	var stdout bytes.Buffer
	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--plan"}, &stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.submitRequests) != 2 || fake.submitRequests[0].Kind != "HostUpgradeRequestV2" || fake.submitRequests[1].Kind != "SubmitOperationRequest" || !fake.submitRequests[1].DryRun {
		t.Fatalf("plan requests = %#v", fake.submitRequests)
	}
	if len(fake.rebootRequests) != 0 {
		t.Fatal("plan rebooted the node")
	}
	if !strings.Contains(stdout.String(), "passed source upgrade prerequisites") || !strings.Contains(stdout.String(), "target image will be checked during staging") {
		t.Fatalf("plan output = %q", stdout.String())
	}
}

func TestHostUpgradePlanUsesShippedBetaRequest(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.nodeStatus.SupportedOperationKinds = []string{"host-upgrade"}
	installKatlcDial(t, func(string) {}, fake)

	var stdout bytes.Buffer
	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--plan"}, &stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.submitRequests) != 1 || fake.submitRequests[0].Kind != "HostUpgradeRequestV2" || fake.submitRequests[0].OperationKind != "host-upgrade" {
		t.Fatalf("plan requests = %#v", fake.submitRequests)
	}
	if !strings.Contains(stdout.String(), "can upgrade to KatlOS 2026.9.0-beta.16") {
		t.Fatalf("plan output = %q", stdout.String())
	}
}

func TestHostUpgradePlanDoesNotRetryRejectedV2Operation(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.submitError = func(*agentapi.SubmitOperationRequest) error {
		return grpcstatus.Error(codes.FailedPrecondition, "source generation is unhealthy")
	}
	installKatlcDial(t, func(string) {}, fake)

	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--plan"}, io.Discard, io.Discard)
	if grpcstatus.Code(err) != codes.FailedPrecondition || len(fake.submitRequests) != 1 || fake.submitRequests[0].OperationKind != "host-upgrade-v2" {
		t.Fatalf("plan error = %v, requests = %#v, want V2 refusal without retry", err, fake.submitRequests)
	}
}

func TestHostUpgradeCombinedPlanExplainsOlderNode(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.nodeStatus.SupportedOperationKinds = []string{"host-upgrade"}
	fake.nodeStatus.InventoryNodeName = "cp-1"
	fake.submitError = func(request *agentapi.SubmitOperationRequest) error {
		return grpcstatus.Error(codes.InvalidArgument, `kind must be "SubmitOperationRequest"`)
	}
	installKatlcDial(t, func(string) {}, fake)

	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--apply-config", "--plan"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "upgrade without --apply-config first") {
		t.Fatalf("run() error = %v", err)
	}
	if len(fake.submitRequests) != 1 || !fake.submitRequests[0].DryRun {
		t.Fatalf("combined plan requests = %#v", fake.submitRequests)
	}
}

func TestHostUpgradeUsesLegacyRequestThroughReboot(t *testing.T) {
	fake := readyHostUpgradeClient()
	fake.nodeStatus.SupportedOperationKinds = []string{"host-upgrade"}
	fake.submitError = func(request *agentapi.SubmitOperationRequest) error {
		if request.Kind == "HostUpgradeRequestV2" {
			return grpcstatus.Error(codes.InvalidArgument, `kind must be "SubmitOperationRequest"`)
		}
		return nil
	}
	installKatlcDial(t, func(string) {}, fake)

	var stdout bytes.Buffer
	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--version", "2026.9.0-beta.16", "--config", writeClusterConfig(t), "--timeout", "1m", "--output", "json"}, &stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.submitRequests) != 3 || fake.submitRequests[1].Kind != "SubmitOperationRequest" || !fake.submitRequests[1].DryRun || fake.submitRequests[2].Kind != "SubmitOperationRequest" || fake.submitRequests[2].DryRun {
		t.Fatalf("upgrade requests = %#v", fake.submitRequests)
	}
	if len(fake.rebootRequests) != 1 {
		t.Fatalf("reboot requests = %d, want one", len(fake.rebootRequests))
	}
	var report hostUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Result != operation.ResultSucceeded || !report.Rebooted || report.BootHealth != generation.HealthStateHealthy {
		t.Fatalf("upgrade report = %#v", report)
	}
}

// A client that preflights after sending the image, or that hides the node's
// reason behind the upload error, fails here.
func TestHostUpgradeLocalArtifactRefusedBeforeUpload(t *testing.T) {
	artifact, _, _ := writeHostUpgradeArtifact(t, "2026.7.0-dev.12", "x86_64", 1<<20+17)
	for _, plan := range []bool{false, true} {
		fake := readyHostUpgradeClient()
		fake.preflightErr = grpcstatus.Error(codes.FailedPrecondition, "the journal of operation op-1 is unreadable; repair it")
		installKatlcDial(t, nil, fake)

		args := []string{"node", "upgrade", "cp-1", "--artifact", artifact, "--config", writeClusterConfig(t), "--timeout", "1m"}
		if plan {
			args = append(args, "--plan")
		}
		err := run(context.Background(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "the journal of operation op-1 is unreadable; repair it") || strings.Contains(err.Error(), "rpc error") {
			t.Fatalf("plan=%v: run() error = %v, want the node's reason", plan, err)
		}
		if len(fake.stageArtifact) != 0 {
			t.Fatalf("plan=%v: uploaded %d chunks before the refusal", plan, len(fake.stageArtifact))
		}
	}
}

func TestHostUpgradeUsesRuntimeArchitectureWithoutKubernetesExtension(t *testing.T) {
	architecture, err := nodeArtifactArchitecture(&agentapi.Generation{RuntimeArchitecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if architecture != "x86_64" {
		t.Fatalf("architecture = %q", architecture)
	}
}

func TestHostUpgradeLocalArtifactUploadsStagesRebootsAndVerifiesHealth(t *testing.T) {
	artifact, contents, digest := writeHostUpgradeArtifact(t, "2026.7.0-dev.12", "x86_64", 1<<20+17)
	fake := readyHostUpgradeClient()
	installKatlcDial(t, func(endpoint string) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("dial endpoint = %q", endpoint)
		}
	}, fake)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--artifact", artifact, "--config", writeClusterConfig(t), "--timeout", "1m", "--output", "json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if len(fake.stageArtifact) != 2 {
		t.Fatalf("artifact chunks = %d, want 2", len(fake.stageArtifact))
	}
	first := fake.stageArtifact[0]
	if first.ApiVersion != operation.APIVersion || first.Kind != "StageHostUpgradeArtifactRequest" || first.ExpectedMachineId != "machine-cp-1" || first.Sha256 != digest || first.SizeBytes != uint64(len(contents)) {
		t.Fatalf("first artifact chunk = %#v", first)
	}
	if next := fake.stageArtifact[1]; next.ApiVersion != "" || next.Kind != "" || next.Sha256 != "" || next.SizeBytes != 0 {
		t.Fatalf("later artifact chunk repeated metadata = %#v", next)
	}
	var uploaded []byte
	for _, chunk := range fake.stageArtifact {
		uploaded = append(uploaded, chunk.Chunk...)
	}
	if !bytes.Equal(uploaded, contents) {
		t.Fatal("uploaded artifact differs from local file")
	}
	request := fake.submitRequest.GetHostUpgrade()
	if request.GetImageUrl() != "" || request.GetImageLocalRef() != hostUpgradeArtifactLocalRef(digest) || request.GetImageSha256() != digest || request.GetImageSizeBytes() != uint64(len(contents)) || !strings.HasPrefix(request.GetCandidateGenerationId(), "katlos-2026.7.0-dev.12-") {
		t.Fatalf("host upgrade request = %#v", request)
	}
	if !strings.Contains(stderr.String(), "uploading local KatlOS 2026.7.0-dev.12 image") || !strings.Contains(stderr.String(), "local KatlOS image uploaded") {
		t.Fatalf("progress = %q", stderr.String())
	}
	var report hostUpgradeReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	absolute, _ := filepath.Abs(artifact)
	if report.Image != absolute || report.Version != "2026.7.0-dev.12" || report.Result != operation.ResultSucceeded || !report.Rebooted {
		t.Fatalf("report = %#v", report)
	}
}

func TestHostUpgradeLocalPlanAcquiresWithoutActivation(t *testing.T) {
	artifact, contents, digest := writeHostUpgradeArtifact(t, "2026.7.0-dev.13", "x86_64", 1024)
	fake := readyHostUpgradeClient()
	installKatlcDial(t, func(endpoint string) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("dial endpoint = %q", endpoint)
		}
	}, fake)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--artifact", artifact, "--config", writeClusterConfig(t), "--plan", "--output", "json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if len(fake.stageArtifact) == 0 {
		t.Fatal("plan did not acquire the image for node-side compatibility validation")
	}
	if strings.Contains(stderr.String(), "staging the upgrade") {
		t.Fatalf("preview reports upgrade mutation: %s", stderr.String())
	}
	if !fake.submitRequest.GetDryRun() {
		t.Fatalf("plan request = %#v", fake.submitRequest)
	}
	request := fake.submitRequest.GetHostUpgrade()
	if request.GetImageLocalRef() != hostUpgradeArtifactLocalRef(digest) || request.GetImageSha256() != digest || request.GetImageSizeBytes() != uint64(len(contents)) {
		t.Fatalf("plan host upgrade request = %#v", request)
	}
	if len(fake.rebootRequests) != 0 {
		t.Fatalf("plan reboot requests = %d", len(fake.rebootRequests))
	}
}

func TestHostUpgradeLocalAlreadyInstalledSkipsReboot(t *testing.T) {
	artifact, _, _ := writeHostUpgradeArtifact(t, "2026.7.0-dev.13", "x86_64", 1024)
	for _, plan := range []bool{true, false} {
		t.Run(fmt.Sprint("plan=", plan), func(t *testing.T) {
			fake := readyHostUpgradeClient()
			fake.upgradePreview.NoChanges = true
			installKatlcDial(t, nil, fake)
			args := []string{"node", "upgrade", "cp-1", "--artifact", artifact, "--config", writeClusterConfig(t), "--output", "json"}
			if plan {
				args = append(args, "--plan")
			}
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatalf("upgrade: %v\n%s", err, stderr.String())
			}
			if len(fake.submitRequests) != 1 || !fake.submitRequests[0].DryRun || len(fake.rebootRequests) != 0 {
				t.Fatalf("unexpected mutation: submits=%d reboots=%d", len(fake.submitRequests), len(fake.rebootRequests))
			}
			var report hostUpgradeReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.Result != "unchanged" || report.Rebooted {
				t.Fatalf("report = %#v", report)
			}
		})
	}
}

func TestHostUpgradeLocalArtifactExplainsAgentUpgradeRequirement(t *testing.T) {
	artifact, _, _ := writeHostUpgradeArtifact(t, "2026.7.0-dev.14", "x86_64", 1024)
	fake := readyHostUpgradeClient()
	fake.stageArtifactSendErr = io.EOF
	fake.stageArtifactCloseErr = grpcstatus.Error(codes.Unimplemented, "unknown method")
	installKatlcDial(t, func(endpoint string) {
		if endpoint != "10.0.0.11:9443" {
			t.Fatalf("dial endpoint = %q", endpoint)
		}
	}, fake)

	err := run(context.Background(), []string{"node", "upgrade", "cp-1", "--artifact", artifact, "--config", writeClusterConfig(t)}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "upgrade it once from a published release, then retry --artifact") {
		t.Fatalf("run() error = %v", err)
	}
	if fake.stageArtifactCloseCalls != 1 {
		t.Fatalf("CloseAndRecv() calls = %d, want status recovery after Send EOF", fake.stageArtifactCloseCalls)
	}
}

func TestHostUpgradeLocalArtifactRejectsRedundantVersion(t *testing.T) {
	err := run(context.Background(), []string{"node", "upgrade", "2026.7.0-dev.14", "--artifact", "upgrade.squashfs", "--config", writeClusterConfig(t)}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "VERSION cannot be combined with --artifact") {
		t.Fatalf("run() error = %v", err)
	}
}

func readyHostUpgradeClient() *fakeKatlcAgentClient {
	fake := &fakeKatlcAgentClient{
		upgradePreview: &agentapi.HostUpgradePreview{
			ImageSha256:    strings.Repeat("b", 64),
			ImageSizeBytes: 4096,
		},
		nodeStatus:      &agentapi.NodeStatus{MachineId: "machine-cp-1", AgentStartId: "before", CurrentGenerationId: "generation-current", BootHealthState: "healthy", SupportedOperationKinds: []string{"host-upgrade-v2"}, Kubernetes: &agentapi.KubernetesStatus{State: "not-configured"}},
		generation:      &agentapi.Generation{GenerationId: "generation-current", RuntimeArchitecture: "x86_64", RuntimeFlavour: "standard"},
		submitAccepted:  &agentapi.OperationAccepted{OperationId: "host-upgrade-01", OperationKind: "host-upgrade"},
		operationStatus: &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "arm-trial-boot"},
	}
	fake.onSubmit = func(request *agentapi.SubmitOperationRequest) {
		if !request.DryRun {
			fake.nodeStatus.CurrentGenerationId = request.GetHostUpgrade().GetCandidateGenerationId()
		}
	}
	fake.onReboot = func(request *agentapi.RebootRequest) {
		fake.nodeStatus.AgentStartId = "after"
		fake.nodeStatus.CurrentGenerationId = request.TargetGenerationId
		fake.generation = &agentapi.Generation{GenerationId: request.TargetGenerationId, CommitState: generation.CommitStateCommitted, BootState: generation.BootStateGood, HealthState: generation.HealthStateHealthy}
	}
	return fake
}

func writeHostUpgradeArtifact(t *testing.T, version, architecture string, size int) (string, []byte, string) {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, "katlos-upgrade-"+version+"-"+architecture+".squashfs")
	contents := bytes.Repeat([]byte("k"), size)
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	digestBytes := sha256.Sum256(contents)
	digest := hex.EncodeToString(digestBytes[:])
	metadata := katlosimage.ArtifactMetadata{
		APIVersion:        katlosimage.APIVersion,
		Kind:              katlosimage.ArtifactMetadataKind,
		ImageRole:         katlosimage.RoleUpgrade,
		Format:            katlosimage.FormatSquashFS,
		Version:           version,
		BuildID:           "test-build",
		Architecture:      architecture,
		RuntimeInterface:  "katl-runtime-1",
		Path:              filepath.Base(path),
		SizeBytes:         int64(size),
		SHA256:            digest,
		ChecksumPath:      filepath.Base(path) + ".sha256",
		EmbeddedIndexPath: "katlos/image.json",
		CreatedAt:         "2026-07-23T12:00:00Z",
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".json", append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, contents, digest
}

func TestConfigApplyDefaultsAutoAndSubmitsAcceptedOperationKind(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus: enrolledNodeAStatus(),
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:              true,
			RequestDigest:         strings.Repeat("c", 64),
			RequestedApplyMode:    generation.ApplyModeAuto,
			AcceptedApplyMode:     generation.ApplyModeLive,
			CandidateGenerationId: "generation-auto",
			ChangedDomains:        []string{"sysctl"},
		},
		stageAccepted: &agentapi.OperationAccepted{
			OperationId:   "generation-apply-auto-01",
			OperationKind: "generation-apply",
			RequestDigest: strings.Repeat("a", 64),
		},
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "node-a.example.test:9443" {
			t.Fatalf("dial endpoint=%q", endpoint)
		}
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply",
		"--context-file", contextPath,
		"--endpoint", "node-a.example.test:9443",
		"--config", configPath,
		"--candidate-generation", "generation-auto",
		"--client-request-id", "req-auto",
		"--acknowledge-storage-wipe", "node-a/data",
		"--rebind-volume", "node-a/data",
		"--output", "json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if fake.validateRequest == nil || fake.validateRequest.ApplyMode != generation.ApplyModeAuto || fake.validateRequest.CandidateGenerationId != "generation-auto" || fake.validateRequest.Actor != "katlctl node apply" || !slices.Equal(fake.validateRequest.DestructiveStorageAcknowledgements, []string{"node-a/data"}) || !slices.Equal(fake.validateRequest.VolumeRebinds, []string{"node-a/data"}) {
		t.Fatalf("validate request = %+v", fake.validateRequest)
	}
	if fake.submitRequest == nil || fake.submitRequest.OperationKind != "generation-apply" || fake.submitRequest.Actor != "katlctl node apply" || fake.submitRequest.GetConfigApply().GetApplyMode() != generation.ApplyModeAuto || !slices.Equal(fake.submitRequest.GetConfigApply().GetDestructiveStorageAcknowledgements(), []string{"node-a/data"}) || !slices.Equal(fake.submitRequest.GetConfigApply().GetVolumeRebinds(), []string{"node-a/data"}) {
		t.Fatalf("submit request = %+v", fake.submitRequest)
	}
	if fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatalf("direct mutation request was sent: stage=%+v apply=%+v", fake.stageRequest, fake.applyRequest)
	}
	assertSuccessfulMutationOutput(t, stdout.Bytes())
}

func TestConfigApplyWarnsBeforeSubmission(t *testing.T) {
	for _, mode := range []string{generation.ApplyModeAuto, generation.ApplyModeLive} {
		t.Run(mode, func(t *testing.T) {
			contextPath := writeNodeAEnrollmentContext(t)
			configPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			const warning = "Live network changes may interrupt management access"
			fake := &fakeKatlcAgentClient{
				nodeStatus:     enrolledNodeAStatus(),
				validateResult: &agentapi.ConfigValidationResult{Accepted: true, AcceptedApplyMode: generation.ApplyModeLive, Diagnostics: []string{warning}},
				stageAccepted:  &agentapi.OperationAccepted{OperationId: "network-apply", OperationKind: "generation-apply"},
			}

			var stdout, stderr bytes.Buffer
			submitted := false
			checkWarning := func() {
				submitted = true
				if !strings.Contains(stderr.String(), warning) {
					t.Fatalf("warning missing before submission: %s", stderr.String())
				}
			}
			fake.onSubmit = func(*agentapi.SubmitOperationRequest) { checkWarning() }
			fake.onApply = func(*agentapi.GenerationApplyRequest) { checkWarning() }

			oldDial := dialKatlcAgent
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
			}
			t.Cleanup(func() { dialKatlcAgent = oldDial })

			err := run(context.Background(), []string{"node", "apply", "--context-file", contextPath, "--endpoint", "node-a.example.test:9443", "--config", configPath, "--mode", mode, "--no-wait", "--output", "json"}, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}

			if !submitted || fake.validateRequest == nil || fake.validateRequest.ApplyMode != mode {
				t.Fatalf("apply was not validated and submitted: %s", stdout.String())
			}
			if strings.Contains(stdout.String(), warning) {
				t.Fatalf("warning polluted JSON stdout: %s", stdout.String())
			}
		})
	}
}

func TestNormalizeDestructiveStorageAcknowledgements(t *testing.T) {
	got, err := normalizeDestructiveStorageAcknowledgements([]string{"worker-1/cache", " cp-1/data "})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"cp-1/data", "worker-1/cache"}) {
		t.Fatalf("normalized acknowledgements = %v", got)
	}
	for _, values := range [][]string{{"cp-1"}, {"CP-1/data"}, {"cp-1/data", "cp-1/data"}} {
		if _, err := normalizeDestructiveStorageAcknowledgements(values); err == nil || !strings.Contains(err.Error(), "--acknowledge-storage-wipe") {
			t.Fatalf("normalize invalid %v error = %v", values, err)
		}
	}
}

func TestNormalizeVolumeRebinds(t *testing.T) {
	got, err := normalizeVolumeRebinds([]string{"worker-1/cache", " cp-1/data "})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"cp-1/data", "worker-1/cache"}) {
		t.Fatalf("normalized rebinds = %v", got)
	}
	if _, err := normalizeVolumeRebinds([]string{"cp-1"}); err == nil || !strings.Contains(err.Error(), "--rebind-volume") {
		t.Fatalf("normalize invalid rebind error = %v", err)
	}
}

func TestConfigApplyPlanValidatesWithAgent(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeKatlcAgentClient{
		nodeStatus: enrolledNodeAStatus(),
		validateResult: &agentapi.ConfigValidationResult{
			Accepted:              true,
			RequestDigest:         strings.Repeat("c", 64),
			CandidateGenerationId: "generation-plan",
			ChangedDomains:        []string{"host-configuration"},
		},
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "node-a.example.test:9443" {
			t.Fatalf("dial endpoint=%q", endpoint)
		}
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply", "validate",
		"--context-file", contextPath,
		"--endpoint", "node-a.example.test:9443",
		"--config", configPath,
		"--mode", generation.ApplyModeNextBoot,
		"--candidate-generation", "generation-plan",
		"--client-request-id", "req-plan",
		"--output", "json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if fake.validateRequest == nil || fake.validateRequest.CandidateGenerationId != "generation-plan" || fake.validateRequest.ClientRequestId != "req-plan" || fake.validateRequest.Actor != "katlctl node apply validate" || fake.validateRequest.ApplyMode != generation.ApplyModeNextBoot {
		t.Fatalf("validate request = %+v", fake.validateRequest)
	}
	if fake.stageRequest != nil || fake.applyRequest != nil {
		t.Fatalf("mutation request was sent: stage=%+v apply=%+v", fake.stageRequest, fake.applyRequest)
	}
	var output map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("decode stdout = %v: %s", err, stdout.String())
	}
	if output["accepted"] != true || output["candidateGenerationId"] != "generation-plan" || !strings.Contains(stdout.String(), `"host-configuration"`) || strings.Contains(stdout.String(), "requestDigest") {
		t.Fatalf("stdout = %s", stdout.String())
	}
}

func TestConfigApplyAlreadyMatchesWithoutSubmittingOperation(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, plan := range []bool{false, true} {
		t.Run(fmt.Sprintf("plan=%t", plan), func(t *testing.T) {
			fake := &fakeKatlcAgentClient{nodeStatus: enrolledNodeAStatus(), validateResult: &agentapi.ConfigValidationResult{
				Accepted:  true,
				NoChanges: true,
			}}
			oldDial := dialKatlcAgent
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
			}
			t.Cleanup(func() { dialKatlcAgent = oldDial })
			args := []string{"node", "apply", "--context-file", contextPath, "--endpoint", "node-a.example.test:9443", "--config", configPath}
			if plan {
				args = append(args, "--plan")
			}
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
			}
			if !strings.Contains(stdout.String(), "configuration already matches") {
				t.Fatalf("stdout = %q", stdout.String())
			}
			if fake.submitRequest != nil || fake.stageRequest != nil || fake.applyRequest != nil {
				t.Fatalf("no-op submitted mutation: submit=%+v stage=%+v apply=%+v", fake.submitRequest, fake.stageRequest, fake.applyRequest)
			}
		})
	}
}

func TestConfigApplyNoChangesPrintsWarnings(t *testing.T) {
	contextPath := writeNodeAEnrollmentContext(t)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, plan := range []bool{false, true} {
		t.Run(fmt.Sprintf("plan=%t", plan), func(t *testing.T) {
			fake := &fakeKatlcAgentClient{nodeStatus: enrolledNodeAStatus(), validateResult: &agentapi.ConfigValidationResult{
				Accepted:  true,
				NoChanges: true,
				Warnings:  []string{"kubeadm config \"cp\" sets node-ip"},
			}}
			oldDial := dialKatlcAgent
			dialKatlcAgent = func(context.Context, string) (katlcAgentConnection, error) {
				return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
			}
			t.Cleanup(func() { dialKatlcAgent = oldDial })
			args := []string{"node", "apply", "--context-file", contextPath, "--endpoint", "node-a.example.test:9443", "--config", configPath}
			if plan {
				args = append(args, "--plan")
			}
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
			}
			if !strings.Contains(stdout.String(), "configuration already matches") {
				t.Fatalf("stdout = %q", stdout.String())
			}
			if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stderr.String(), "sets node-ip") {
				t.Fatalf("stderr = %q, want the warning", stderr.String())
			}
			if fake.submitRequest != nil || fake.stageRequest != nil || fake.applyRequest != nil {
				t.Fatalf("no-op submitted mutation")
			}
		})
	}
}

func assertSuccessfulMutationOutput(t *testing.T, data []byte) {
	t.Helper()
	var status agentapi.OperationStatus
	if err := protojson.Unmarshal(data, &status); err != nil {
		t.Fatalf("decode mutation result: %v\n%s", err, data)
	}
	if !status.Terminal || status.Result != operation.ResultSucceeded || status.OperationId != "" || status.RequestDigest != "" {
		t.Fatalf("mutation result = %+v", &status)
	}
}

func TestConfigApplyStatusQueriesGenerationFromAgent(t *testing.T) {
	fake := &fakeKatlcAgentClient{
		generation: &agentapi.Generation{
			GenerationId: "generation-1",
			ConfigApply: &agentapi.ConfigApplyStatus{
				Phase:              generation.ConfigApplyPhaseNextBoot,
				AcceptedApplyMode:  generation.ApplyModeNextBoot,
				ChangedDomains:     []string{"host-configuration"},
				RequestedApplyMode: generation.ApplyModeNextBoot,
			},
		},
	}
	oldDial := dialKatlcAgent
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		if endpoint != "node-a.example.test:9443" {
			t.Fatalf("dial endpoint=%q", endpoint)
		}
		return katlcAgentConnection{Client: fake, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = oldDial })

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply", "status",
		"--endpoint", "node-a.example.test:9443",
		"--generation", "generation-1",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if fake.generationRequest == nil || fake.generationRequest.GenerationId != "generation-1" || !fake.generationRequest.IncludeConfigApply {
		t.Fatalf("generation request = %+v", fake.generationRequest)
	}
	if !strings.Contains(stdout.String(), `"generationId"`) || !strings.Contains(stdout.String(), `"generation-1"`) || !strings.Contains(stdout.String(), `"phase"`) || !strings.Contains(stdout.String(), `"next-boot"`) {
		t.Fatalf("stdout = %s", stdout.String())
	}
}

func TestConfigApplyStatusReportsFailureRollbackAndKubeadmRedacted(t *testing.T) {
	root := t.TempDir()
	secret := "abcdef.0123456789abcdef"
	writeConfigApplyFixture(t, root, configApplyFixture{
		GenerationID:       "2026.06.05-004",
		PreviousGeneration: "2026.06.05-003",
		Mode:               generation.ApplyModeNextBoot,
		Phase:              generation.ConfigApplyPhaseFailed,
		Domains:            []string{"kubeadm-config"},
		FailureReason:      "desired kubeadm input contains join token " + secret,
		Kubeadm: generation.KubeadmActionRequired{
			Required: true,
			Reason:   "operator must run kubeadm with token " + secret,
		},
	})
	writeConfigApplyFixture(t, root, configApplyFixture{
		GenerationID:       "2026.06.05-005",
		PreviousGeneration: "2026.06.05-004",
		Mode:               generation.ApplyModeLive,
		Phase:              generation.ConfigApplyPhaseRolledBack,
		Domains:            []string{"host-configuration"},
		RollbackTarget:     "2026.06.05-004",
	})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"node", "apply", "status",
		"--root", root,
		"--active-generation", "2026.06.05-004",
		"--next-boot-generation", "2026.06.05-005",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr = %s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), secret) {
		t.Fatalf("status output leaked secret:\n%s", stdout.String())
	}
	var report configApplyReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.Active == nil || report.Active.Phase != generation.ConfigApplyPhaseFailed {
		t.Fatalf("active report = %#v", report.Active)
	}
	if !report.Active.KubeadmActionRequired.Required || !strings.Contains(report.Active.KubeadmActionRequired.Reason, "[REDACTED BOOTSTRAP TOKEN]") {
		t.Fatalf("kubeadm report = %#v", report.Active.KubeadmActionRequired)
	}
	if !strings.Contains(report.Active.FailureReason, "[REDACTED BOOTSTRAP TOKEN]") {
		t.Fatalf("failure reason = %q", report.Active.FailureReason)
	}
	if report.NextBoot == nil || report.NextBoot.Phase != generation.ConfigApplyPhaseRolledBack || report.NextBoot.RollbackTarget != "2026.06.05-004" {
		t.Fatalf("rolled-back report = %#v", report.NextBoot)
	}
}

func TestAddressOverrideValidation(t *testing.T) {
	var overrides addressOverrides
	if err := overrides.Set("bad"); err == nil {
		t.Fatal("Set() error = nil, want node=address validation")
	}
	if err := overrides.Set("node=10.0.0.10"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if overrides.values["node"].String() != "10.0.0.10" {
		t.Fatalf("values = %#v", overrides.values)
	}
}

func TestPrintBootstrapResultHidesOperationReference(t *testing.T) {
	var stdout bytes.Buffer
	printBootstrapResult(&stdout, cluster.Result{Phases: []cluster.Phase{{
		Name:        "bootstrap-init",
		Node:        "cp-1",
		Status:      "failed",
		OperationID: "bootstrap-init-1",
	}}})
	if got := stdout.String(); strings.Contains(got, "operation-id") || strings.Contains(got, "digest") || !strings.Contains(got, "phase=bootstrap-init node=cp-1 status=failed") {
		t.Fatalf("stdout = %q", got)
	}
}

func TestOperatorCommandsHideIntegrityDigestFlags(t *testing.T) {
	for _, args := range [][]string{
		{"install", "apply", "--help"},
		{"config", "render-node", "--help"},
		{"cluster", "apply", "--help"},
		{"cluster", "bootstrap", "--help"},
		{"node", "upgrade", "--help"},
		{"operations", "status", "--help"},
	} {
		var stdout, stderr bytes.Buffer
		if err := run(context.Background(), args, &stdout, &stderr); err != nil {
			t.Fatalf("run(%v) error = %v", args, err)
		}
		for _, hidden := range []string{"config-bundle-digest", "request-digest", "image-sha256", "image-size-bytes", "desired-config-sha256", "expected-live-sha256", "kubernetes-sha256", "snapshot-sha256", "member-list-sha256", "field-delta"} {
			if !strings.Contains(stdout.String(), hidden) {
				continue
			}
			t.Fatalf("run(%v) exposed digest plumbing:\n%s", args, stdout.String())
		}
	}
}

type configApplyFixture struct {
	GenerationID       string
	PreviousGeneration string
	Mode               string
	Phase              string
	Domains            []string
	FailureReason      string
	RollbackTarget     string
	Kubeadm            generation.KubeadmActionRequired
}

type fakeKatlcAgentClient struct {
	agentapi.KatlcAgentClient
	kubeconfigResponse      *agentapi.KubeconfigResponse
	stageAccepted           *agentapi.OperationAccepted
	stageRequest            *agentapi.GenerationApplyRequest
	applyRequest            *agentapi.GenerationApplyRequest
	validateResult          *agentapi.ConfigValidationResult
	validateErr             error
	validateRequest         *agentapi.ValidateConfigRequest
	submitRequest           *agentapi.SubmitOperationRequest
	submitRequests          []*agentapi.SubmitOperationRequest
	submitAccepted          *agentapi.OperationAccepted
	upgradePreview          *agentapi.HostUpgradePreview
	nodeStatus              *agentapi.NodeStatus
	nodeStatusErr           error
	etcdStatus              *agentapi.EtcdStatus
	etcdStatusErr           error
	onGetNodeStatus         func()
	generation              *agentapi.Generation
	generationList          *agentapi.ListGenerationsResponse
	generationRequest       *agentapi.GetGenerationRequest
	generationErr           error
	admissions              *agentapi.ExtensionAdmissions
	admissionsErr           error
	admissionsRequest       *agentapi.GetExtensionAdmissionsRequest
	operationStatus         *agentapi.OperationStatus
	operationRequest        *agentapi.GetOperationRequest
	operations              *agentapi.ListOperationsResponse
	operationLists          []*agentapi.ListOperationsResponse
	operationsRequest       *agentapi.ListOperationsRequest
	onSubmit                func(*agentapi.SubmitOperationRequest)
	onApply                 func(*agentapi.GenerationApplyRequest)
	submitError             func(*agentapi.SubmitOperationRequest) error
	rebootRequests          []*agentapi.RebootRequest
	onReboot                func(*agentapi.RebootRequest)
	shutdownRequests        []*agentapi.ShutdownRequest
	onShutdown              func(*agentapi.ShutdownRequest)
	stageArtifact           []*agentapi.StageHostUpgradeArtifactRequest
	stageArtifactErr        error
	preflightErr            error
	rebootWarnings          []string
	stageArtifactSendErr    error
	stageArtifactCloseErr   error
	stageArtifactCloseCalls int
}

func (f *fakeKatlcAgentClient) GetKubeconfig(context.Context, *agentapi.GetKubeconfigRequest, ...grpc.CallOption) (*agentapi.KubeconfigResponse, error) {
	if f.kubeconfigResponse == nil {
		return nil, fmt.Errorf("unexpected GetKubeconfig")
	}
	return f.kubeconfigResponse, nil
}

func (f *fakeKatlcAgentClient) ReadJournal(context.Context, *agentapi.JournalRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentapi.JournalEntry], error) {
	return nil, fmt.Errorf("unexpected ReadJournal")
}

type fakeHostUpgradeArtifactClient struct {
	grpc.ClientStream
	client *fakeKatlcAgentClient
}

type fakeWipeClusterConnector struct {
	clients map[string]*fakeKatlcAgentClient
}

type fakeKubectlRunner struct {
	calls   [][]string
	results []readiness.CommandResult
	errs    []error
}

func (r *fakeKubectlRunner) Run(_ context.Context, argv []string) (readiness.CommandResult, error) {
	r.calls = append(r.calls, append([]string(nil), argv...))
	var result readiness.CommandResult
	if len(r.results) > 0 {
		result = r.results[0]
		r.results = r.results[1:]
	}
	var err error
	if len(r.errs) > 0 {
		err = r.errs[0]
		r.errs = r.errs[1:]
	}
	return result, err
}

func newFakeWipeClusterConnector(clients map[string]*fakeKatlcAgentClient) *fakeWipeClusterConnector {
	return &fakeWipeClusterConnector{clients: clients}
}

func (c *fakeWipeClusterConnector) Connect(_ context.Context, node inventory.PlannedNode) (cluster.AgentConnection, error) {
	client := c.clients[node.Name]
	if client == nil {
		return cluster.AgentConnection{}, errors.New("missing fake katlc agent for " + node.Name)
	}
	if client.nodeStatus != nil {
		if client.nodeStatus.EnrollmentId == "" {
			client.nodeStatus.EnrollmentId = node.EnrollmentID
		}
		if client.nodeStatus.InventoryNodeName == "" {
			client.nodeStatus.InventoryNodeName = node.Name
		}
	}
	return cluster.AgentConnection{
		Endpoint: node.ManagementEndpoint().String(),
		Client:   client,
		Close:    func() error { return nil },
	}, nil
}

func readyWipeClusterClient(machineID string) *fakeKatlcAgentClient {
	return &fakeKatlcAgentClient{
		nodeStatus: &agentapi.NodeStatus{
			ApiVersion:              operation.APIVersion,
			MachineId:               machineID,
			CurrentGenerationId:     "generation-0",
			SupportedOperationKinds: []string{wipeClusterOperationKind},
		},
		submitAccepted: &agentapi.OperationAccepted{
			OperationId:   "wipe-" + machineID,
			OperationKind: wipeClusterOperationKind,
			RequestDigest: strings.Repeat("a", 64),
			InitialStatus: &agentapi.OperationStatus{Phase: "completed", Terminal: true, Result: "succeeded"},
		},
	}
}

func (c *fakeKatlcAgentClient) GetNodeStatus(context.Context, *agentapi.GetNodeStatusRequest, ...grpc.CallOption) (*agentapi.NodeStatus, error) {
	if c.onGetNodeStatus != nil {
		c.onGetNodeStatus()
	}
	if c.nodeStatus != nil && c.nodeStatus.EnrollmentId == "" && c.nodeStatus.MachineId != "" {
		name := strings.TrimPrefix(c.nodeStatus.MachineId, "machine-")
		if name == "a" {
			name = "cp-1"
		}
		c.nodeStatus.InventoryNodeName = name
		c.nodeStatus.EnrollmentId = "enrollment-" + name
	}
	return c.nodeStatus, c.nodeStatusErr
}

func (c *fakeKatlcAgentClient) GetEtcdStatus(context.Context, *agentapi.GetEtcdStatusRequest, ...grpc.CallOption) (*agentapi.EtcdStatus, error) {
	return c.etcdStatus, c.etcdStatusErr
}

func (c *fakeKatlcAgentClient) Reboot(_ context.Context, req *agentapi.RebootRequest, _ ...grpc.CallOption) (*agentapi.RebootAccepted, error) {
	c.rebootRequests = append(c.rebootRequests, req)
	if c.onReboot != nil {
		c.onReboot(req)
	}
	return &agentapi.RebootAccepted{Scheduled: true, TargetGenerationId: req.TargetGenerationId, Warnings: c.rebootWarnings}, nil
}

func (c *fakeKatlcAgentClient) Shutdown(_ context.Context, req *agentapi.ShutdownRequest, _ ...grpc.CallOption) (*agentapi.ShutdownAccepted, error) {
	c.shutdownRequests = append(c.shutdownRequests, req)
	if c.onShutdown != nil {
		c.onShutdown(req)
	}
	return &agentapi.ShutdownAccepted{Scheduled: true}, nil
}

func (c *fakeKatlcAgentClient) ValidateConfig(_ context.Context, req *agentapi.ValidateConfigRequest, _ ...grpc.CallOption) (*agentapi.ConfigValidationResult, error) {
	c.validateRequest = req
	if c.validateErr != nil {
		return nil, c.validateErr
	}
	return c.validateResult, nil
}

func (c *fakeKatlcAgentClient) ApplyGeneration(_ context.Context, req *agentapi.GenerationApplyRequest, _ ...grpc.CallOption) (*agentapi.OperationAccepted, error) {
	c.applyRequest = req
	if c.onApply != nil {
		c.onApply(req)
	}
	return c.stageAccepted, nil
}

func (c *fakeKatlcAgentClient) StageGeneration(_ context.Context, req *agentapi.GenerationApplyRequest, _ ...grpc.CallOption) (*agentapi.OperationAccepted, error) {
	c.stageRequest = req
	return c.stageAccepted, nil
}

func (c *fakeKatlcAgentClient) PreflightHostUpgrade(context.Context, *agentapi.PreflightHostUpgradeRequest, ...grpc.CallOption) (*agentapi.PreflightHostUpgradeResult, error) {
	if c.preflightErr != nil {
		return nil, c.preflightErr
	}
	return &agentapi.PreflightHostUpgradeResult{}, nil
}

func (c *fakeKatlcAgentClient) StageHostUpgradeArtifact(context.Context, ...grpc.CallOption) (grpc.ClientStreamingClient[agentapi.StageHostUpgradeArtifactRequest, agentapi.HostUpgradeArtifactStaged], error) {
	return &fakeHostUpgradeArtifactClient{client: c}, nil
}

func (s *fakeHostUpgradeArtifactClient) Send(request *agentapi.StageHostUpgradeArtifactRequest) error {
	copyRequest := proto.Clone(request).(*agentapi.StageHostUpgradeArtifactRequest)
	s.client.stageArtifact = append(s.client.stageArtifact, copyRequest)
	if s.client.stageArtifactSendErr != nil {
		return s.client.stageArtifactSendErr
	}
	return s.client.stageArtifactErr
}

func (s *fakeHostUpgradeArtifactClient) CloseAndRecv() (*agentapi.HostUpgradeArtifactStaged, error) {
	s.client.stageArtifactCloseCalls++
	if s.client.stageArtifactCloseErr != nil {
		return nil, s.client.stageArtifactCloseErr
	}
	if s.client.stageArtifactErr != nil {
		return nil, s.client.stageArtifactErr
	}
	first := s.client.stageArtifact[0]
	localRef := hostUpgradeArtifactLocalRef(first.Sha256)
	if first.Kind == "StageKubernetesUpgradeArtifactRequest" {
		localRef = kubernetesUpgradeArtifactLocalRef(first.Sha256)
	}
	return &agentapi.HostUpgradeArtifactStaged{
		LocalRef:  localRef,
		Sha256:    first.Sha256,
		SizeBytes: first.SizeBytes,
	}, nil
}

func (c *fakeKatlcAgentClient) SubmitOperation(_ context.Context, req *agentapi.SubmitOperationRequest, _ ...grpc.CallOption) (*agentapi.OperationAccepted, error) {
	req = proto.Clone(req).(*agentapi.SubmitOperationRequest)
	if c.onSubmit != nil {
		c.onSubmit(req)
	}
	c.submitRequest = req
	c.submitRequests = append(c.submitRequests, req)
	if c.submitError != nil {
		if err := c.submitError(req); err != nil {
			return nil, err
		}
	}
	if req.DryRun {
		var preview *agentapi.HostUpgradePreview
		if (req.OperationKind == "host-upgrade-v2" || req.OperationKind == "host-upgrade-handoff" || req.Kind == "HostUpgradeRequestV2") && req.HostUpgrade != nil && c.upgradePreview != nil {
			preview = proto.Clone(c.upgradePreview).(*agentapi.HostUpgradePreview)
			if req.HostUpgrade.ImageSha256 != "" {
				preview.ImageSha256 = req.HostUpgrade.ImageSha256
				preview.ImageSizeBytes = req.HostUpgrade.ImageSizeBytes
			}
		}
		return &agentapi.OperationAccepted{
			HostUpgradePreview: preview,
			OperationKind:      req.OperationKind,
			RequestDigest:      strings.Repeat("d", 64),
			InitialStatus:      &agentapi.OperationStatus{Phase: "dry-run"},
		}, nil
	}
	if req.OperationKind == "kubeadm-upgrade-prepare" {
		return &agentapi.OperationAccepted{OperationId: "prepared-" + req.ExpectedInventoryNodeName}, nil
	}
	if c.submitAccepted != nil {
		return c.submitAccepted, nil
	}
	return c.stageAccepted, nil
}

func (c *fakeKatlcAgentClient) CreateWorkerJoinMaterial(context.Context, *agentapi.CreateWorkerJoinMaterialRequest, ...grpc.CallOption) (*agentapi.CreateWorkerJoinMaterialResponse, error) {
	return nil, nil
}

func (c *fakeKatlcAgentClient) GetOperation(_ context.Context, req *agentapi.GetOperationRequest, _ ...grpc.CallOption) (*agentapi.OperationStatus, error) {
	c.operationRequest = req
	if strings.HasPrefix(req.OperationId, "prepared-") {
		return &agentapi.OperationStatus{Terminal: true, Result: operation.ResultSucceeded, Phase: "etcd-prepared", EtcdUpgrade: testKubernetesUpgradeEtcd()}, nil
	}
	if c.operationStatus != nil && c.operationStatus.Result == operation.ResultSucceeded && c.operationStatus.EtcdUpgrade == nil && c.submitRequest != nil && c.submitRequest.OperationKind == "kubeadm-upgrade" && c.submitRequest.KubernetesSysextUpdate.GetUpgradeRole() != "worker" {
		out := proto.Clone(c.operationStatus).(*agentapi.OperationStatus)
		out.EtcdUpgrade = testKubernetesUpgradeEtcd()
		return out, nil
	}
	if c.operationStatus == nil {
		accepted := c.stageAccepted
		if c.submitAccepted != nil {
			accepted = c.submitAccepted
		}
		status := &agentapi.OperationStatus{OperationId: req.OperationId, Phase: "completed", Terminal: true, Result: "succeeded"}
		if accepted != nil {
			status.OperationKind = accepted.GetOperationKind()
		}
		return status, nil
	}
	return c.operationStatus, nil
}

func (c *fakeKatlcAgentClient) ListOperations(_ context.Context, req *agentapi.ListOperationsRequest, _ ...grpc.CallOption) (*agentapi.ListOperationsResponse, error) {
	c.operationsRequest = req
	if len(c.operationLists) > 0 {
		response := c.operationLists[0]
		c.operationLists = c.operationLists[1:]
		return response, nil
	}
	if c.operations == nil {
		return &agentapi.ListOperationsResponse{}, nil
	}
	return c.operations, nil
}

func (c *fakeKatlcAgentClient) WatchOperation(context.Context, *agentapi.WatchOperationRequest, ...grpc.CallOption) (agentapi.KatlcAgent_WatchOperationClient, error) {
	return nil, nil
}

func (c *fakeKatlcAgentClient) ListGenerations(context.Context, *agentapi.ListGenerationsRequest, ...grpc.CallOption) (*agentapi.ListGenerationsResponse, error) {
	return c.generationList, nil
}

func (c *fakeKatlcAgentClient) GetExtensionAdmissions(_ context.Context, req *agentapi.GetExtensionAdmissionsRequest, _ ...grpc.CallOption) (*agentapi.ExtensionAdmissions, error) {
	c.admissionsRequest = req
	if c.admissions == nil && c.admissionsErr == nil {
		return &agentapi.ExtensionAdmissions{Records: []byte(`{"records":[]}`)}, nil
	}
	return c.admissions, c.admissionsErr
}

func (c *fakeKatlcAgentClient) GetGeneration(_ context.Context, req *agentapi.GetGenerationRequest, _ ...grpc.CallOption) (*agentapi.Generation, error) {
	c.generationRequest = req
	return c.generation, c.generationErr
}

func writeConfigApplyFixture(t *testing.T, root string, fixture configApplyFixture) {
	t.Helper()
	previous := configApplyBaseRecord(fixture.PreviousGeneration)
	record, err := generation.NewRuntimeConfigRecord(generation.RuntimeConfigRequest{
		GenerationID:       fixture.GenerationID,
		Previous:           previous,
		SourceDigest:       strings.Repeat("d", 64),
		GeneratedConfext:   configApplyConfext(fixture.GenerationID),
		ChangedDomains:     fixture.Domains,
		RequestedApplyMode: fixture.Mode,
		AcceptedApplyMode:  fixture.Mode,
		Kubeadm:            fixture.Kubeadm,
		CreatedAt:          time.Date(2026, 6, 5, 18, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NewRuntimeConfigRecord() error = %v", err)
	}
	metadataPath, err := generation.MetadataPath(root, fixture.GenerationID)
	if err != nil {
		t.Fatalf("MetadataPath() error = %v", err)
	}
	if err := generation.WriteRecord(metadataPath, record); err != nil {
		t.Fatalf("WriteRecord() error = %v", err)
	}
	status, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
		GenerationID:       fixture.GenerationID,
		PreviousGeneration: fixture.PreviousGeneration,
		RequestedApplyMode: fixture.Mode,
		AcceptedApplyMode:  fixture.Mode,
		ChangedDomains:     fixture.Domains,
		HealthState:        "unknown",
		Kubeadm:            fixture.Kubeadm,
		UpdatedAt:          time.Date(2026, 6, 5, 18, 5, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NewConfigApplyStatus() error = %v", err)
	}
	status.Phase = fixture.Phase
	status.FailureReason = fixture.FailureReason
	status.DomainActions = []generation.ConfigApplyDomainAction{{
		Domain: fixture.Domains[0],
		Action: "fixture",
		Status: generation.ConfigApplyActionPassed,
	}}
	if fixture.RollbackTarget != "" {
		status.Rollback = &generation.ConfigApplyRollback{
			TargetGenerationID: fixture.RollbackTarget,
			Result:             generation.ConfigApplyActionPassed,
			Reason:             "fixture rollback",
		}
	}
	statusPath, err := generation.ConfigApplyStatusPath(root, fixture.GenerationID)
	if err != nil {
		t.Fatalf("ConfigApplyStatusPath() error = %v", err)
	}
	if err := generation.WriteConfigApplyStatus(statusPath, status); err != nil {
		t.Fatalf("WriteConfigApplyStatus() error = %v", err)
	}
}

func configApplyBaseRecord(id string) generation.Record {
	return generation.Record{
		APIVersion:     generation.APIVersion,
		Kind:           generation.Kind,
		GenerationID:   id,
		RuntimeVersion: "0.1.0",
		Root: generation.RootSelection{
			Slot:                  "root-a",
			PartitionUUID:         "11111111-2222-3333-4444-555555555555",
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			RuntimeArtifactSHA256: strings.Repeat("a", 64),
		},
		Boot: generation.BootSelection{UKIPath: "/efi/EFI/Linux/katl-" + id + ".efi"},
		Sysexts: []generation.ExtensionRef{{
			Name:            "kubernetes",
			Path:            "/var/lib/katl/generations/" + id + "/sysext/kubernetes.raw",
			ActivationPath:  "/run/extensions/kubernetes.raw",
			SHA256:          strings.Repeat("b", 64),
			ArtifactVersion: "k8s-v1.36.1",
			PayloadVersion:  "v1.36.1",
			Architecture:    "x86_64",
			Compatibility: generation.ExtensionCompatibility{
				RuntimeInterfaces: []string{"katl-runtime-1"},
			},
		}},
		Confexts: []generation.GeneratedConfext{configApplyConfext(id)},
		KernelCommandLine: []string{
			"root=PARTUUID=11111111-2222-3333-4444-555555555555",
			"rootfstype=squashfs",
			"ro",
		},
		CreatedAt:   time.Date(2026, 6, 5, 17, 0, 0, 0, time.UTC),
		BootState:   "good",
		HealthState: "healthy",
	}
}

func configApplyConfext(id string) generation.GeneratedConfext {
	return generation.GeneratedConfext{
		Name:           "katl-node",
		Path:           "/var/lib/katl/generations/" + id + "/confext",
		ActivationPath: "/run/confexts/katl-node",
		SHA256:         strings.Repeat("d", 64),
		Compatibility: generation.ConfextCompatibility{
			ID:           "katl",
			VersionID:    "0.1.0",
			ConfextLevel: 1,
		},
	}
}

func TestParseVSockCredentialRef(t *testing.T) {
	cid, port, err := parseVSockCredentialRef("vsock:1234:10240")
	if err != nil {
		t.Fatalf("parseVSockCredentialRef() error = %v", err)
	}
	if cid != 1234 || port != 10240 {
		t.Fatalf("cid=%d port=%d", cid, port)
	}
	for _, value := range []string{"agent/cp-1", "vsock:0:10240", "vsock:abc:10240"} {
		if _, _, err := parseVSockCredentialRef(value); err == nil {
			t.Fatalf("parseVSockCredentialRef(%q) error = nil, want validation", value)
		}
	}
}

func TestVMTestAgentTransportWritesPerNodeTranscript(t *testing.T) {
	transcriptDir := t.TempDir()
	guestDir := t.TempDir()
	secretPath := filepath.Join(guestDir, "admin.conf")
	if err := os.WriteFile(secretPath, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write secret fixture: %v", err)
	}
	oldDial := dialVMTestAgent
	dialVMTestAgent = func(_ context.Context, cid, port uint32, transcript string) (*vmtest.AgentClient, error) {
		nameByCID := map[uint32]string{
			1234: "cp-1",
			5678: "worker-1",
		}
		nodeName, ok := nameByCID[cid]
		if !ok || port != 10240 {
			t.Fatalf("dial cid=%d port=%d", cid, port)
		}
		if transcript != filepath.Join(transcriptDir, nodeName+".jsonl") {
			t.Fatalf("transcript = %q", transcript)
		}
		serverConn, clientConn := net.Pipe()
		server := vmtest.NewAgentServer("test")
		server.AllowedFilePaths = []string{guestDir + string(os.PathSeparator)}
		server.CommandRunner = commandRunnerFunc(func(context.Context, *vmtestpb.RunCommandRequest) (*vmtestpb.CommandResult, error) {
			return &vmtestpb.CommandResult{ExitStatus: 0, Stdout: []byte("ok"), StdoutBytes: 2}, nil
		})
		done := make(chan error, 1)
		go func() { done <- server.Serve(context.Background(), serverConn) }()
		client := vmtest.NewAgentClient(clientConn, transcript)
		t.Cleanup(func() {
			_ = client.Close()
			if err := <-done; err != nil {
				t.Fatalf("agent server: %v", err)
			}
		})
		return client, nil
	}
	t.Cleanup(func() { dialVMTestAgent = oldDial })

	transport := vmtestAgentTransport{TranscriptDir: transcriptDir}
	_, err := transport.RunCommand(context.Background(), inventory.PlannedNode{
		Name:   "cp-1",
		Access: inventory.Access{Method: "agent", CredentialRef: "vsock:1234:10240"},
	}, readiness.CommandRequest{
		Argv:            []string{"kubeadm", "init"},
		SensitiveOutput: true,
	})
	if err != nil {
		t.Fatalf("RunCommand() error = %v", err)
	}
	_, err = transport.ReadFile(context.Background(), inventory.PlannedNode{
		Name:   "cp-1",
		Access: inventory.Access{Method: "agent", CredentialRef: "vsock:1234:10240"},
	}, readiness.FileRequest{
		Path:      secretPath,
		Sensitive: true,
	})
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	_, err = transport.RunCommand(context.Background(), inventory.PlannedNode{
		Name:   "worker-1",
		Access: inventory.Access{Method: "agent", CredentialRef: "vsock:5678:10240"},
	}, readiness.CommandRequest{
		Argv:            []string{"kubeadm", "join"},
		SensitiveOutput: true,
	})
	if err != nil {
		t.Fatalf("worker RunCommand() error = %v", err)
	}
	entries := readTranscript(t, filepath.Join(transcriptDir, "cp-1.jsonl"))
	if len(entries) != 2 {
		t.Fatalf("transcript entries = %#v", entries)
	}
	if entries[0].Method != "RunCommand" || entries[0].Redaction != "output" || entries[0].StdoutBytes != 2 {
		t.Fatalf("transcript entry = %#v", entries[0])
	}
	if entries[1].Method != "ReadFile" || entries[1].Redaction != "sensitive" || !entries[1].SensitiveOutput {
		t.Fatalf("file transcript entry = %#v", entries[1])
	}
	workerEntries := readTranscript(t, filepath.Join(transcriptDir, "worker-1.jsonl"))
	if len(workerEntries) != 1 {
		t.Fatalf("worker transcript entries = %#v", workerEntries)
	}
	if workerEntries[0].Method != "RunCommand" || workerEntries[0].Redaction != "output" || !workerEntries[0].SensitiveOutput {
		t.Fatalf("worker transcript entry = %#v", workerEntries[0])
	}
}

type commandRunnerFunc func(context.Context, *vmtestpb.RunCommandRequest) (*vmtestpb.CommandResult, error)

func (f commandRunnerFunc) Run(ctx context.Context, req *vmtestpb.RunCommandRequest) (*vmtestpb.CommandResult, error) {
	return f(ctx, req)
}

type transcriptEntry struct {
	Method          string   `json:"method"`
	Argv            []string `json:"argv,omitempty"`
	Redaction       string   `json:"redaction,omitempty"`
	StdoutBytes     uint32   `json:"stdoutBytes,omitempty"`
	SensitiveOutput bool     `json:"sensitiveOutput,omitempty"`
}

func readTranscript(t *testing.T, path string) []transcriptEntry {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer file.Close()
	var entries []transcriptEntry
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry transcriptEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatalf("decode transcript: %v", err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
	return entries
}

func writeInventory(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	data := `controlPlaneEndpoint: api.katl.test:6443
kubernetesVersion: v1.36.1
nodes:
- name: cp-1
  address: 10.0.0.11
  systemRole: control-plane
  access:
    method: agent
  kubeadmConfig:
    ref: control-plane
    path: /etc/katl/kubeadm/control-plane/config.yaml
    intent: control-plane
  kubernetesVersion: v1.36.1
  enrollmentID: enrollment-cp-1
  machineID: cp-machine
- name: worker-1
  address: 10.0.0.21
  systemRole: worker
  access:
    method: agent
  kubeadmConfig:
    ref: worker
    path: /etc/katl/kubeadm/worker/config.yaml
    intent: worker
  kubernetesVersion: v1.36.1
  enrollmentID: enrollment-worker-1
  machineID: worker-machine
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeKatlctlConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "katlctl.yaml")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func configBundleSource() string {
	return `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: mtls
  controlPlaneEndpoint:
    host: api.katl.test
    port: 6443
  kubernetes:
    version: v1.36.1
  defaults:
    install:
      systemDisk:
        minSizeMiB: 32768
    access:
      ssh:
        authorizedKeys:
          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example
  nodes:
    - name: cp-1
      controlPlane: true
      management:
        address: 10.0.0.11
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-root
`
}

func writeConfigBundle(t *testing.T) (string, string) {
	t.Helper()
	sourcePath := writeClusterConfig(t)
	archive, result, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	bundlePath := filepath.Join(filepath.Dir(sourcePath), "cluster.katlcfg")
	if err := os.WriteFile(bundlePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	return bundlePath, result.Digest
}

func writeClusterConfig(t *testing.T) string {
	t.Helper()
	writeTestEnrollmentContext(t, "lab", workstation.Node{
		Name:               "cp-1",
		ManagementEndpoint: "10.0.0.11:9443",
		SystemRole:         inventory.RoleControlPlane,
		EnrollmentID:       "enrollment-cp-1",
		MachineID:          "machine-cp-1",
	})
	if _, _, err := ensureManagementIdentity("lab", io.Discard); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatal(err)
	}
	return sourcePath
}

func writeTestEnrollmentContext(t *testing.T, clusterName string, nodes ...workstation.Node) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "katlctl.yaml")
	cfg := workstation.Config{
		CurrentContext: "test",
		Contexts:       []workstation.Context{{Name: "test", Cluster: clusterName}},
		Clusters:       []workstation.Cluster{{Name: clusterName, Nodes: nodes}},
	}
	if err := workstation.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KATLCTL_CONFIG", path)
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	return path
}

func writeNodeAEnrollmentContext(t *testing.T) string {
	t.Helper()
	return writeTestEnrollmentContext(t, "raw-config", workstation.Node{
		Name:               "node-a",
		ManagementEndpoint: "node-a.example.test:9443",
		SystemRole:         inventory.RoleControlPlane,
		EnrollmentID:       "enrollment-node-a",
		MachineID:          "machine-node-a",
	})
}

func enrolledNodeAStatus() *agentapi.NodeStatus {
	return &agentapi.NodeStatus{
		MachineId:           "machine-node-a",
		EnrollmentId:        "enrollment-node-a",
		InventoryNodeName:   "node-a",
		CurrentGenerationId: "generation-0",
	}
}

func writeMultiControlPlaneClusterConfig(t *testing.T) string {
	t.Helper()
	writeTestEnrollmentContext(
		t, "lab",
		workstation.Node{Name: "cp-1", ManagementEndpoint: "10.0.0.11:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-1", MachineID: "cp-machine"},
		workstation.Node{Name: "cp-2", ManagementEndpoint: "10.0.0.12:9443", SystemRole: inventory.RoleControlPlane, EnrollmentID: "enrollment-cp-2", MachineID: "machine-cp-2"},
	)
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	source := strings.Replace(configBundleSource(), `
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-root
`, `
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-root
    - name: cp-2
      controlPlane: true
      management:
        address: 10.0.0.12
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-2-root
`, 1)
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	return sourcePath
}

func TestClusterBootstrapWarnsDerivedEndpoint(t *testing.T) {
	derivedSource := strings.Replace(configBundleSource(), "  controlPlaneEndpoint:\n    host: api.katl.test\n    port: 6443\n", "", 1)
	for _, test := range []struct {
		name   string
		source string
		want   bool
	}{
		{name: "configured", source: configBundleSource()},
		{name: "derived", source: derivedSource, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := runAgentBootstrap
			runAgentBootstrap = func(_ context.Context, request cluster.Request, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
				return cluster.Result{DryRun: true, Plan: inventory.Plan{InitNode: request.InitNode}}, nil
			}
			t.Cleanup(func() { runAgentBootstrap = old })
			configPath := writeClusterConfig(t)
			if err := os.WriteFile(configPath, []byte(test.source), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), []string{"cluster", "bootstrap", "--config", configPath, "--plan"}, &stdout, &stderr); err != nil {
				t.Fatalf("bootstrap error = %v, stderr=%s", err, stderr.String())
			}
			warned := strings.Contains(stderr.String(), "control-plane endpoint 10.0.0.11:6443 is derived") && strings.Contains(stderr.String(), "set spec.controlPlaneEndpoint to a stable VIP or DNS name")
			if warned != test.want {
				t.Fatalf("derived endpoint warning = %t, want %t; stderr:\n%s", warned, test.want, stderr.String())
			}
		})
	}
}

// --version names a published release, so it takes the release grammar; a
// local build's version is accepted only from its image metadata.
func TestReleaseVersion(t *testing.T) {
	for input, want := range map[string]bool{
		"2026.7.0": true, "v2026.7.0-rc.1": true, " 2026.9.0-beta.16 ": true,
		"2026.7.0-local.1a2b3c4": false, "2026.13.0": false, "2026.07.0": false, "cp-1": false,
	} {
		if got := isReleaseVersion(input); got != want {
			t.Errorf("isReleaseVersion(%q) = %v, want %v", input, got, want)
		}
	}
}
