package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const secretFilesRefusal = "secret files are not supported by this katlctl yet (#1534)"

func secretFilesSource() string {
	return strings.Replace(strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1), "  nodes:\n", `    hostConfiguration:
      secretFiles:
        db:
          files:
            - name: password
              source:
                env: DB_PASSWORD
  nodes:
`, 1)
}

// Rejects a gate that checks only one submitting command, one config form, or
// that lets a command contact its node before refusing: every submitter must
// return the refusal for a ClusterConfig and for a prebuilt bundle, with no
// node endpoint reachable.
func TestSubmittingCommandsRefuseSecretFilesBeforeContactingNodes(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "katlctl.yaml"))
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(secretFilesSource()), 0o644); err != nil {
		t.Fatal(err)
	}
	var bundleOut bytes.Buffer
	bundlePath := filepath.Join(dir, "cluster.katlcfg")
	if err := run(context.Background(), []string{"config", "bundle", sourcePath, "--output", bundlePath}, &bundleOut, &bundleOut); err != nil {
		t.Fatalf("config bundle must accept secret files: %v\n%s", err, bundleOut.String())
	}

	var commands [][]string
	for path := range submitsConfig {
		commands = append(commands, strings.Fields(strings.TrimPrefix(path, "katlctl ")))
	}
	for _, config := range []string{sourcePath, bundlePath} {
		for _, command := range commands {
			args := append(append([]string{}, command...), "--config", config)
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), args, &stdout, &stderr)
			if err == nil || err.Error() != secretFilesRefusal {
				t.Errorf("%v error = %v, want %q", args, err, secretFilesRefusal)
			}
		}
	}
}

// readsConfig lists commands whose --config only selects topology or reads
// values; they never send the configuration to a node.
var readsConfig = map[string]bool{
	"katlctl cluster etcd defrag":                 true,
	"katlctl cluster etcd members":                true,
	"katlctl cluster etcd remove":                 true,
	"katlctl cluster etcd snapshot":               true,
	"katlctl cluster kubeconfig":                  true,
	"katlctl cluster status":                      true,
	"katlctl cluster wipe":                        true,
	"katlctl context save":                        true,
	"katlctl install ssh":                         true,
	"katlctl install status":                      true,
	"katlctl kubernetes upgrade":                  true,
	"katlctl management enable-mtls":              true,
	"katlctl management identity create":          true,
	"katlctl management identity export":          true,
	"katlctl management identity recover":         true,
	"katlctl management identity rotate":          true,
	"katlctl node encryption enroll-tpm":          true,
	"katlctl node encryption recovery-key":        true,
	"katlctl node encryption rotate-recovery-key": true,
	"katlctl node encryption status":              true,
	"katlctl node generations list":               true,
	"katlctl node generations remove":             true,
	"katlctl node generations select":             true,
	"katlctl node logs":                           true,
	"katlctl node reboot":                         true,
	"katlctl node shutdown":                       true,
	"katlctl node status":                         true,
	"katlctl node wipe":                           true,
	"katlctl operations list":                     true,
	"katlctl operations status":                   true,
	"katlctl system-extension status":             true,
}

// Rejects a new command with --config that nobody classified as submitting or
// not, and a stale entry for a command that no longer exists.
func TestConfigCommandsAreClassified(t *testing.T) {
	root := newKatlctlCommand(context.Background(), &bytes.Buffer{}, &bytes.Buffer{})
	seen := map[string]bool{}
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		if command.Flags().Lookup("config") != nil {
			seen[command.CommandPath()] = true
			if !submitsConfig[command.CommandPath()] && !readsConfig[command.CommandPath()] {
				t.Errorf("%s has --config but is not classified; add it to submitsConfig if it sends configuration to a node, else to readsConfig", command.CommandPath())
			}
		}
		for _, sub := range command.Commands() {
			walk(sub)
		}
	}
	walk(root)
	for path := range submitsConfig {
		if !seen[path] {
			t.Errorf("submitsConfig lists %q, which has no --config flag", path)
		}
	}
	for path := range readsConfig {
		if !seen[path] {
			t.Errorf("readsConfig lists %q, which has no --config flag", path)
		}
	}
}

// Rejects a gate that refuses every config: a config without secret files
// must reach the command's own handling.
func TestSubmittingCommandsAcceptConfigWithoutSecretFiles(t *testing.T) {
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "katlctl.yaml"))
	sourcePath := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(configBundleSource()), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"cluster", "apply", "--config", sourcePath, "--timeout", "1s"}, &stdout, &stderr)
	if err != nil && err.Error() == secretFilesRefusal {
		t.Fatalf("cluster apply refused a config without secret files")
	}
}
