package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mountingTool makes the mount commands that run records act on the fake root,
// which the mount owner reads back from its mount table.
func mountingTool(run ToolRunner) ToolRunner {
	return func(ctx context.Context, argv []string, started func(int)) ToolResult {
		result := run(ctx, argv, started)
		if result.Err != nil || result.ExitStatus != 0 {
			return result
		}
		target := argv[len(argv)-1]
		root, mount, ok := strings.Cut(target, "/run/katl/")
		if !ok {
			return result
		}
		mount = "/run/katl/" + mount
		table := filepath.Join(root, "proc/self/mountinfo")
		data, _ := os.ReadFile(table)
		line := "90 1 7:0 / " + mount + " ro,nosuid,nodev - erofs /dev/loop0 ro\n"
		var err error
		switch {
		case argv[0] == "systemd-dissect" && slices.Contains(argv, "--mkdir"):
			for _, unit := range []string{"kubelet.service", "kubelet.service.d/10-kubeadm.conf"} {
				file := filepath.Join(target, "usr/lib/systemd/system", unit)
				err = os.MkdirAll(filepath.Dir(file), 0o755)
				if err == nil {
					err = os.WriteFile(file, []byte("[Unit]\n"), 0o644)
				}
			}
			if err == nil {
				err = os.MkdirAll(filepath.Dir(table), 0o755)
			}
			if err == nil {
				err = os.WriteFile(table, append(data, line...), 0o644)
			}
		case argv[0] == "mountpoint" && !strings.Contains(string(data), line):
			return ToolResult{ExitStatus: 32}
		case argv[0] == "umount", argv[0] == "systemd-dissect" && argv[1] == "--umount":
			err = os.RemoveAll(target)
			if err == nil {
				err = os.Mkdir(target, 0o755)
			}
			if err == nil {
				err = os.WriteFile(table, []byte(strings.ReplaceAll(string(data), line, "")), 0o644)
			}
		}
		if err != nil {
			return ToolResult{Err: err, ExitStatus: 1}
		}
		return result
	}
}

func assertKubernetesPayload(t *testing.T, root, sha256 string) {
	t.Helper()
	want := "/run/katl/extensions/kubernetes/" + sha256
	if got, err := os.Readlink(filepath.Join(root, "run/katl/kubernetes")); err != nil || got != want {
		t.Fatalf("Kubernetes payload link = %q, %v, want %q", got, err, want)
	}
}
