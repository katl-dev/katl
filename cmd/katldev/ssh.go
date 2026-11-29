package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/katl-dev/katl/internal/vmtest"
	"github.com/spf13/cobra"
)

// exitError carries the exit status of a command that ran on a world node, so
// katldev exits with the status the command returned.
type exitError struct{ code int }

func (err exitError) Error() string { return fmt.Sprintf("exit status %d", err.code) }

func newWorldSSHCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ssh NODE [-- COMMAND...]",
		Short: "Open a root shell on a world node, or run one command there",
		Long: "Open a root shell on a world node, or run one command there. Several words after -- run as one command with\n" +
			"each word passed as typed; a single word is a shell command line. stdin, stdout, stderr and the exit status pass\n" +
			"through, so output can be redirected and files copied. The command uses only the world's own SSH key and\n" +
			"known_hosts, never the SSH keys, agent or configuration of the current user.",
		Example: "  katldev world ssh cp-1\n" +
			"  katldev world ssh cp-1 -- journalctl -b -1 > cp-1.log\n" +
			"  katldev world ssh cp-1 -- 'cat > /tmp/x' < x",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.MinimumNArgs(1)(cmd, args); err != nil {
				return err
			}
			if len(args) > 1 && cmd.ArgsLenAtDash() != 1 {
				return errors.New("separate the command from the node name with --, for example katldev world ssh cp-1 -- uptime")
			}
			return nil
		},
		RunE: func(_ *cobra.Command, args []string) error {
			manager, err := loadInstallerManager(stdout, stderr)
			if err != nil {
				return err
			}
			return manager.ssh(ctx, args[0], args[1:])
		},
	}
}

// stateDir holds the world state that outlives katldev world remove: the
// ClusterConfig, the katlctl config and the world SSH key.
func (manager installerManager) stateDir() string {
	return filepath.Join(manager.repoRoot, "_build", "katldev")
}

// worldSSHKey returns the private key path of the world's SSH key pair,
// generating the pair on first use. It lives beside cluster.yaml, which
// authorizes it, so the two stay together across world resets.
func (manager installerManager) worldSSHKey() (string, error) {
	private, _, err := vmtest.EnsureWorldSSHKey(vmtest.World{CacheDir: manager.stateDir()})
	return private, err
}

func (manager installerManager) ssh(ctx context.Context, name string, command []string) error {
	world, err := manager.requireWorld()
	if err != nil {
		return err
	}
	node, err := manager.worldNode(world, name)
	if err != nil {
		return err
	}
	observation, err := manager.observe(ctx, world, node)
	if err != nil {
		return err
	}
	address, err := observation.sshAddress()
	if err != nil {
		return err
	}
	return manager.execSSH(ctx, address, command, os.Stdin)
}

// sshAddress returns the address at which the node's running KatlOS answered
// the last observation, or an error that names the node's state and the next
// step. After a readdress this is the address the VM holds until it reboots.
func (observation nodeObservation) sshAddress() (netip.Addr, error) {
	name := observation.Node.Name
	switch {
	case !observation.Exists:
		return netip.Addr{}, fmt.Errorf("%s has no VM; run katldev world start", name)
	case observation.DomainState != "running":
		return netip.Addr{}, fmt.Errorf("%s is %s; run katldev world start", name, observation.DomainState)
	case observation.Installer != "":
		return netip.Addr{}, fmt.Errorf("%s is still in the installer (%s); install it as katldev world status describes, then retry", name, observation.Installer)
	case !observation.KatlOS:
		return netip.Addr{}, fmt.Errorf("%s is running but has no address yet; run katldev world status, or katldev world console %s to watch it boot", name, name)
	}
	address, err := netip.ParseAddr(observation.State.IPAddress)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%s has no usable address (%q); run katldev world status", name, observation.State.IPAddress)
	}
	return address, nil
}

// sshArgs isolates ssh from the current user's SSH setup: no ssh_config,
// agent or default identities, and a known_hosts file that belongs to the
// world, which removes it together with the VMs whose host keys it records.
func sshArgs(privateKey, knownHosts string, address netip.Addr, command []string) []string {
	args := []string{
		"-F", "none",
		"-i", privateKey,
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "BatchMode=yes",
		"-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "LogLevel=ERROR",
		"-l", "root",
		address.String(),
	}
	return append(args, remoteCommand(command)...)
}

// remoteCommand returns the ssh command arguments. ssh joins them with spaces
// for the remote shell, so several words are quoted to reach the node as typed,
// while a single word stays a shell command line, as in 'cat > /tmp/x'.
func remoteCommand(command []string) []string {
	if len(command) <= 1 {
		return command
	}
	return []string{vmtest.ShellCommand(command...)}
}

func (manager installerManager) execSSH(ctx context.Context, address netip.Addr, command []string, stdin io.Reader) error {
	privateKey, err := manager.worldSSHKey()
	if err != nil {
		return err
	}
	ssh := firstNonEmpty(manager.sshPath, "ssh")
	args := sshArgs(privateKey, filepath.Join(manager.worldDir(), "known_hosts"), address, command)
	cmd := exec.CommandContext(ctx, ssh, args...)
	cmd.Stdin = stdin
	cmd.Stdout = manager.stdout
	cmd.Stderr = manager.stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return exitError{code: exit.ExitCode()}
	}
	return err
}
