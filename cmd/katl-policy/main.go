// Command katl-policy prints the effective agent policy and enforces it at
// agent spawn.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

const usage = "usage: scripts/katl-policy show\n       scripts/katl-policy get TIER\n       scripts/katl-policy check-spawn < HOOK_PAYLOAD"

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "katl-policy:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, now time.Time) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, usage)
		return nil
	}
	switch {
	case args[0] == "show" && len(args) == 1:
		p, err := loadPolicy(repoPath(), localPolicyPath(), now, stderr)
		if err != nil {
			return err
		}
		p.show(stdout)
		return nil
	case args[0] == "get" && len(args) == 2:
		p, err := loadPolicy(repoPath(), localPolicyPath(), now, stderr)
		if err != nil {
			return err
		}
		sel, err := p.lookup(args[1])
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, sel.String())
		return nil
	case args[0] == "check-spawn" && len(args) == 1:
		// A hook that fails closed would block every agent, so any problem
		// reading the policy or the payload allows the spawn with a warning.
		if err := denySpawn(stdin, stdout, stderr, now); err != nil {
			fmt.Fprintln(stderr, "katl-policy: allowing the spawn unchecked:", err)
		}
		return nil
	}
	return errors.New(usage)
}

func denySpawn(stdin io.Reader, stdout, stderr io.Writer, now time.Time) error {
	payload, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	p, err := loadPolicy(repoPath(), localPolicyPath(), now, stderr)
	if err != nil {
		return err
	}
	reason, err := checkSpawn(payload, p)
	if err != nil || reason == "" {
		return err
	}
	out, err := denial(reason)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", out)
	return err
}
