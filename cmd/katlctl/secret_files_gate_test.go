package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

	commands := [][]string{
		{"install", "apply"},
		{"cluster", "apply"},
		{"cluster", "bootstrap"},
		{"node", "join", "cp-1"},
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
