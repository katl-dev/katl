package main

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/vmtest"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestSSHAddress(t *testing.T) {
	running := nodeObservation{
		Node:        vmtest.Node{Name: "cp-1", Address: "192.0.2.10", PreviousAddress: "192.0.2.11"},
		State:       installerState{IPAddress: "192.0.2.11"},
		Exists:      true,
		DomainState: "running",
		KatlOS:      true,
	}
	for _, test := range []struct {
		name    string
		change  func(*nodeObservation)
		want    string
		wantErr []string
	}{
		{name: "observed address, not the reservation", want: "192.0.2.11"},
		{name: "missing VM", change: func(o *nodeObservation) { o.Exists = false }, wantErr: []string{"cp-1 has no VM", "katldev world start"}},
		{name: "stopped VM", change: func(o *nodeObservation) { o.DomainState = "shut off" }, wantErr: []string{"cp-1 is shut off", "katldev world start"}},
		{name: "installer", change: func(o *nodeObservation) { o.KatlOS, o.Installer = false, "waiting-for-config" }, wantErr: []string{"cp-1 is still in the installer (waiting-for-config)", "katldev world status"}},
		{name: "no answer yet", change: func(o *nodeObservation) { o.KatlOS, o.State.IPAddress = false, "" }, wantErr: []string{"cp-1 is running", "katldev world status", "katldev world console cp-1"}},
		{name: "unusable recorded address", change: func(o *nodeObservation) { o.State.IPAddress = "cp-1.local" }, wantErr: []string{"cp-1 has no usable address", "katldev world status"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := running
			if test.change != nil {
				test.change(&observation)
			}
			got, err := observation.sshAddress()
			if len(test.wantErr) > 0 {
				for _, want := range test.wantErr {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("sshAddress() error = %v, want it to contain %q", err, want)
					}
				}
				return
			}
			if err != nil || got.String() != test.want {
				t.Fatalf("sshAddress() = %s, %v; want %s", got, err, test.want)
			}
		})
	}
}

func TestSSHUnknownNodeListsWorldNodes(t *testing.T) {
	manager := testManager(t, newFakeLibvirt(t))
	world, err := manager.createWorld(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mustAddWorldNode(t, world, true)

	err = manager.ssh(context.Background(), "cp-9", nil)
	if err == nil || !strings.Contains(err.Error(), "no VM cp-9") || !strings.Contains(err.Error(), "cp-1") {
		t.Fatalf("ssh() error = %v, want the unknown node and the world's VMs", err)
	}
}

func TestWorldSSHKeyIsStable(t *testing.T) {
	manager := testManager(t, newFakeLibvirt(t))
	first, err := manager.worldSSHKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.worldSSHKey()
	if err != nil || second != first {
		t.Fatalf("worldSSHKey() = %q, %v; want the first key %q", second, err, first)
	}
	if !strings.HasPrefix(first, manager.stateDir()) {
		t.Fatalf("key %s is outside the world state directory %s", first, manager.stateDir())
	}

}

// TestSSHArgsIgnoreCurrentUserSSHSetup asks ssh itself for the configuration it
// would use while an agent is available.
func TestSSHArgsIgnoreCurrentUserSSHSetup(t *testing.T) {
	ssh := workstationtest.Tool(t, "ssh")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "/operator/agent.sock")
	key := filepath.Join(t.TempDir(), "world_key")
	if err := os.WriteFile(key, []byte("not a real key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")

	args := sshArgs(key, knownHosts, netip.MustParseAddr("192.0.2.7"), nil)
	// ssh reads the user config from the account database, not $HOME, so only
	// the argument can be checked here.
	if len(args) < 2 || args[0] != "-F" || args[1] != "none" {
		t.Fatalf("ssh args = %q, want -F none first so no ssh_config is read", args)
	}
	output, err := exec.Command(ssh, append([]string{"-G"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G: %v\n%s", err, output)
	}
	got := map[string][]string{}
	for line := range strings.SplitSeq(string(output), "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			got[key] = append(got[key], value)
		}
	}
	for key, want := range map[string]string{
		"hostname":              "192.0.2.7",
		"user":                  "root",
		"port":                  "22",
		"identitiesonly":        "yes",
		"identityagent":         "none",
		"userknownhostsfile":    knownHosts,
		"stricthostkeychecking": "accept-new",
	} {
		if len(got[key]) != 1 || got[key][0] != want {
			t.Errorf("ssh %s = %v, want %q", key, got[key], want)
		}
	}
	if len(got["identityfile"]) != 1 || got["identityfile"][0] != key {
		t.Errorf("ssh identityfile = %v, want only the world key %s", got["identityfile"], key)
	}
	if len(got["proxycommand"]) != 0 {
		t.Errorf("ssh proxycommand = %v, want none", got["proxycommand"])
	}
}

func TestExecSSHPassesThroughStreamsAndExitStatus(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\ncat\necho remote-stderr >&2\nexit 7\n"
	fakeSSH := filepath.Join(dir, "ssh")
	if err := os.WriteFile(fakeSSH, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	manager := installerManager{repoRoot: t.TempDir(), stdout: &stdout, stderr: &stderr, sshPath: fakeSSH}

	err := manager.execSSH(context.Background(), netip.MustParseAddr("192.0.2.7"), []string{"cat > /tmp/x"}, strings.NewReader("payload\n"))

	var exit exitError
	if !errors.As(err, &exit) || exit.code != 7 {
		t.Fatalf("execSSH() error = %v, want exit status 7", err)
	}
	if stdout.String() != "payload\n" || stderr.String() != "remote-stderr\n" {
		t.Fatalf("stdout = %q, stderr = %q; want stdin on stdout and the remote stderr", stdout.String(), stderr.String())
	}
	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := manager.worldSSHKey()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	if lines[len(lines)-2] != "192.0.2.7" || lines[len(lines)-1] != "cat > /tmp/x" {
		t.Fatalf("ssh args = %q, want the address then the one command argument", lines)
	}
	if !strings.Contains(string(recorded), "\n"+privateKey+"\n") || !strings.Contains(string(recorded), "UserKnownHostsFile="+filepath.Join(manager.worldDir(), "known_hosts")+"\n") {
		t.Fatalf("ssh args = %q, want the world key and the world known_hosts", lines)
	}
}

// TestExecSSHRunsCommandWordsAsTyped replaces ssh and sshd with a script that,
// like ssh, joins the words after the address with spaces and runs the result
// in a shell.
func TestExecSSHRunsCommandWordsAsTyped(t *testing.T) {
	dir := t.TempDir()
	fakeSSH := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\nwhile [ \"$1\" != 192.0.2.7 ]; do shift; done\nshift\nexec sh -c \"$*\"\n"
	if err := os.WriteFile(fakeSSH, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddr("192.0.2.7")

	for _, test := range []struct {
		name       string
		command    []string
		wantStdout string
		wantExit   int
	}{
		{name: "words keep their grouping", command: []string{"sh", "-c", "exit 7"}, wantExit: 7},
		{name: "spaces and quotes", command: []string{"printf", "%s|", "a b", `it's "x"`, "$HOME;"}, wantStdout: `a b|it's "x"|$HOME;|`},
		{name: "empty word", command: []string{"printf", "[%s]", ""}, wantStdout: "[]"},
		{name: "single word is a shell command line", command: []string{"echo one; exit 3"}, wantStdout: "one\n", wantExit: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			manager := installerManager{repoRoot: t.TempDir(), stdout: &stdout, stderr: &stderr, sshPath: fakeSSH}

			err := manager.execSSH(context.Background(), address, test.command, strings.NewReader(""))

			var exit exitError
			switch {
			case test.wantExit == 0 && err != nil:
				t.Fatalf("execSSH() error = %v, want success", err)
			case test.wantExit != 0 && (!errors.As(err, &exit) || exit.code != test.wantExit):
				t.Fatalf("execSSH() error = %v, want exit status %d", err, test.wantExit)
			}
			if stdout.String() != test.wantStdout || stderr.Len() != 0 {
				t.Fatalf("stdout = %q, stderr = %q; want stdout %q and no stderr", stdout.String(), stderr.String(), test.wantStdout)
			}
		})
	}
}
