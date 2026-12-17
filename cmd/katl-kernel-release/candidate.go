package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/kernelrelease"
	"github.com/katl-dev/katl/internal/retry"
	"github.com/katl-dev/katl/internal/sourcefetch"
)

// captureTimeout bounds the repository queries and downloads of one capture.
// It stays below the capture step's budget in kernel-update.yml, so that a
// slow capture fails with its own error.
const captureTimeout = 10 * time.Minute

func candidate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("katl-kernel-release candidate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flavour := flags.String("flavour", "standard", "standard or lts")
	fedora := flags.String("fedora-release", "", "Fedora release")
	architecture := flags.String("architecture", "x86_64", "RPM architecture")
	release := flags.String("kernel-release", "", "optional exact kernel release; empty discovers latest")
	output := flags.String("output", "_build/kernel-candidate", "private candidate output directory")
	repository := flags.String("repository", "ghcr.io/katl-dev/katl/kernel-inputs", "retained OCI repository")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *fedora == "" {
		return fmt.Errorf("candidate requires --fedora-release")
	}
	if !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(*fedora) {
		return fmt.Errorf("Fedora release must be a positive integer")
	}
	if *release != "" && !regexp.MustCompile(`^[0-9][a-zA-Z0-9._+-]*$`).MatchString(*release) {
		return fmt.Errorf("kernel release must be a safe RPM version and release")
	}
	absoluteOutput, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	*output = absoluteOutput
	names, err := kernelrelease.Names(*flavour)
	if err != nil {
		return err
	}
	if *architecture != "x86_64" {
		return fmt.Errorf("kernel inputs support x86_64")
	}
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	dnfScratch, err := os.MkdirTemp("", "katl-kernel-dnf-")
	if err != nil {
		return fmt.Errorf("create temporary kernel repository state: %w", err)
	}
	defer os.RemoveAll(dnfScratch)
	// Candidate resolution is the only place that queries moving repositories.
	// Every subsequent build consumes the resulting retained byte identity.
	query := []string{"--quiet", "--releasever=" + *fedora, "--forcearch=" + *architecture}
	key := "/usr/share/distribution-gpg-keys/fedora/RPM-GPG-KEY-fedora-" + *fedora + "-primary"
	if *flavour == "lts" {
		base := "https://download.copr.fedorainfracloud.org/results/kwizart/kernel-longterm-6.18/"
		query = append(query, "--repofrompath=katl-kernel-longterm,"+base+"fedora-"+*fedora+"-"+*architecture+"/", "--repo=katl-kernel-longterm")
		key = base + "pubkey.gpg"
	}
	selector := names[0]
	if *release != "" {
		selector += "-" + *release
	}
	rows, err := queryRPMs(ctx, dnfScratch, append(query, "repoquery", "--latest-limit=1", "--arch="+*architecture, "--queryformat=%{name}\t%{full_nevra}\t%{version}-%{release}.%{arch}\t%{location}\n", selector), stderr)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("kernel discovery requires one %s candidate, got %d", selector, len(rows))
	}
	selected := strings.Split(rows[0], "\t")
	if len(selected) != 4 {
		return fmt.Errorf("invalid kernel discovery result")
	}
	set := kernelrelease.Set{SchemaVersion: 1, FedoraRelease: *fedora, Architecture: *architecture, Flavour: *flavour, KernelRelease: selected[2]}
	if !regexp.MustCompile(`^[0-9][a-zA-Z0-9._+-]*$`).MatchString(set.KernelRelease) || !strings.HasSuffix(set.KernelRelease, ".fc"+*fedora+"."+*architecture) {
		return fmt.Errorf("discovered kernel does not match the selected Fedora release and architecture")
	}
	if *release != "" && *release != set.KernelRelease {
		return fmt.Errorf("resolved kernel does not match the requested release")
	}
	if *release == "" {
		path := filepath.Join("kernels", "fedora-"+*fedora, *architecture, *flavour+".json")
		if err := rejectKernelDowngrade(ctx, path, set.KernelRelease); err != nil {
			return err
		}
	}
	// Keep incomplete captures private; only the final lock names usable bytes.
	if err := os.MkdirAll(*output, 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(*output, ".capture-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	rpms := filepath.Join(staging, "rpms")
	if err := os.Mkdir(rpms, 0o755); err != nil {
		return err
	}
	db := filepath.Join(staging, "rpmdb")
	if strings.HasPrefix(key, "https://") {
		keyPath := filepath.Join(staging, "signing-key.gpg")
		if err := download(ctx, key, keyPath, 1024*1024); err != nil {
			return err
		}
		key = keyPath
	}
	if err := command(ctx, stderr, "rpmkeys", "--dbpath", db, "--import", key); err != nil {
		return err
	}
	for i, name := range names {
		selector := name + "-" + set.KernelRelease
		rows, err := queryRPMs(ctx, dnfScratch, append(query, "repoquery", "--arch="+*architecture, "--queryformat=%{name}\t%{full_nevra}\t%{location}\t%{repoid}\n", selector), stderr)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return fmt.Errorf("kernel capture requires one matching %s RPM", selector)
		}
		fields := strings.Split(rows[0], "\t")
		if len(fields) != 4 || fields[0] != name || fields[1] != name+"-0:"+set.KernelRelease {
			return fmt.Errorf("kernel package %s does not match the selected build", name)
		}
		path := filepath.Join(rpms, selector+".rpm")
		origin := fields[2]
		if *flavour == "standard" {
			// Fetch and record the same canonical HTTPS origin, independent of
			// the mirror selected by discovery. RPM signatures verify the bytes.
			switch fields[3] {
			case "fedora":
				origin = "https://dl.fedoraproject.org/pub/fedora/linux/releases/" + *fedora + "/Everything/" + *architecture + "/os/Packages/k/" + filepath.Base(path)
			case "updates":
				origin = "https://dl.fedoraproject.org/pub/fedora/linux/updates/" + *fedora + "/Everything/" + *architecture + "/Packages/k/" + filepath.Base(path)
			default:
				return fmt.Errorf("unexpected standard kernel repository %q", fields[3])
			}
		}
		if err := download(ctx, origin, path, 512*1024*1024); err != nil {
			return err
		}
		if err := command(ctx, stderr, "rpmkeys", "--define", "_pkgverify_level signature", "--dbpath", db, "--checksig", path); err != nil {
			return err
		}
		actual, err := exec.CommandContext(ctx, "rpm", "-qp", "--queryformat", "%{NAME}-%{EPOCHNUM}:%{VERSION}-%{RELEASE}.%{ARCH}", path).Output()
		if err != nil || string(actual) != fields[1] {
			return fmt.Errorf("downloaded RPM identity does not match %s", fields[1])
		}
		role := "runtime"
		if i == len(names)-1 {
			role = "build"
		}
		blob, err := payloadbundle.DescribeFile(path, role, kernelrelease.RPMMediaType, filepath.Base(path))
		if err != nil {
			return err
		}
		set.Packages = append(set.Packages, kernelrelease.Package{Name: name, NEVRA: fields[1], SourceURL: origin, Descriptor: blob.Descriptor})
	}
	lock, err := kernelrelease.Export(ctx, set, rpms, filepath.Join(*output, "layout"), *repository)
	if err != nil {
		return err
	}
	if err := kernelrelease.Write(filepath.Join(*output, "lock.json"), lock); err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(lock)
}

// queryRPMs runs one repository query. dnf5 reports only an exit status, so
// any failure is retried while ctx lasts.
func queryRPMs(ctx context.Context, scratch string, args []string, stderr io.Writer) ([]string, error) {
	var data []byte
	backoff := retry.NewBackoff(time.Second, 5*time.Second)
	if err := backoff.DoAttempts(ctx, 3, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, "scripts/dnf5-repoquery", append([]string{scratch}, args...)...)
		cmd.Stderr = stderr
		var err error
		data, err = cmd.Output()
		return err
	}, func(error) bool { return true }); err != nil {
		return nil, fmt.Errorf("query kernel RPMs: %w", err)
	}
	rows := strings.TrimSpace(string(data))
	if rows == "" {
		return nil, nil
	}
	return strings.Split(rows, "\n"), nil
}

func command(ctx context.Context, stderr io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// download fetches an input that the caller authenticates by RPM signature or
// takes as the signing key from its HTTPS origin.
func download(ctx context.Context, url, destination string, limit int64) error {
	if !strings.HasPrefix(url, "https://") {
		return fmt.Errorf("kernel capture requires HTTPS origins")
	}
	return sourcefetch.FetchUnpinned(ctx, http.DefaultClient, url, destination, limit)
}

func rejectKernelDowngrade(ctx context.Context, path, release string) error {
	current, err := kernelrelease.Read(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// Lock validation and discovery restrict releases to safe RPM characters.
	// The supported package set has epoch zero; architecture is not EVR.
	architecture := "." + current.Architecture
	left := "0:" + strings.TrimSuffix(release, architecture)
	right := "0:" + strings.TrimSuffix(current.KernelRelease, architecture)
	data, err := exec.CommandContext(ctx, "rpm", "--eval", `%{lua:print(rpm.vercmp("`+left+`", "`+right+`"))}`).Output()
	if err != nil {
		return fmt.Errorf("compare discovered kernel EVR: %w", err)
	}
	switch strings.TrimSpace(string(data)) {
	case "-1":
		return fmt.Errorf("discovered kernel %s is older than committed %s; use --kernel-release for an intentional rollback", release, current.KernelRelease)
	case "0", "1":
		return nil
	default:
		return fmt.Errorf("invalid RPM version comparison result")
	}
}
