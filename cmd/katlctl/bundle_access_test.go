package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

// A config bundle carries no workstation credentials, so on a workstation with
// no saved context every command that needs them must name one that succeeds,
// and none may treat the secrets file beside the ClusterConfig as a lost key.
func TestBundleWithoutSavedContextNamesSourceContextSave(t *testing.T) {
	cluster := freshWorkstation(t)
	agent := installMTLSAgent(t, cluster.secretsPath, "cp-1", firstBootClient("gen-0"))
	const advised = "katlctl context save --config CLUSTER.yaml"

	commands := map[string][]string{
		"context save":      {"context", "save", "--config", cluster.bundlePath},
		"cluster apply":     {"cluster", "apply", "--config", cluster.bundlePath, "--plan"},
		"cluster bootstrap": {"cluster", "bootstrap", "--config", cluster.bundlePath},
		"node status":       {"node", "status", "cp-1", "--config", cluster.bundlePath},
		"cluster status":    {"cluster", "status", "--config", cluster.bundlePath},
	}
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(context.Background(), command, &stdout, &stderr)

			output := stdout.String() + stderr.String()
			if err != nil {
				output += err.Error()
			}
			if !strings.Contains(output, advised) {
				t.Fatalf("output does not advise %q:\n%s", advised, output)
			}
			for _, refuse := range []string{".katlkey", "identity recover", cluster.bundlePath + "'"} {
				if strings.Contains(output, refuse) {
					t.Fatalf("output contains %q:\n%s", refuse, output)
				}
			}
		})
	}
	if agent.attempts.Load() != 0 {
		t.Fatalf("dialled the node %d times without credentials", agent.attempts.Load())
	}

	if err := run(context.Background(), []string{"context", "save", "--config", cluster.sourcePath}, io.Discard, io.Discard); err != nil {
		t.Fatalf("advised context save: %v", err)
	}
	var stderr bytes.Buffer
	if err := run(context.Background(), []string{"node", "status", "cp-1", "--config", cluster.bundlePath}, io.Discard, &stderr); err != nil {
		t.Fatalf("node status from the bundle after context save: %v\n%s", err, stderr.String())
	}
}
