package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
	"github.com/katl-dev/katl/internal/sysextimage"
	"oras.land/oras-go/v2/errdef"
)

type repeated []string

func (r *repeated) String() string { return strings.Join(*r, ",") }

func (r *repeated) Set(value string) error {
	*r = append(*r, value)
	return nil
}

func runCheckRuntime(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("katl-kubernetes-release check-runtime", flag.ContinueOnError)
	flags.SetOutput(stderr)
	payload := flags.String("payload", "", "extracted Kubernetes payload directory")
	published := flags.Bool("published", false, "the payload is from a published bundle")
	var roots repeated
	flags.Var(&roots, "runtime-root", "extracted KatlOS runtime root directory (repeatable)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *payload == "" || len(roots) == 0 {
		return errors.New("check-runtime requires --payload DIR and at least one --runtime-root DIR")
	}

	var failures []error
	for _, root := range roots {
		check := kubernetesrelease.RuntimeCheck{Payload: *payload, Root: root, Published: *published}
		failures = append(failures, check.Run())
	}
	if err := errors.Join(failures...); err != nil {
		fmt.Fprintln(stderr, err)
		return fmt.Errorf("Kubernetes payload %s does not work on every runtime root", *payload)
	}
	_, err := fmt.Fprintf(stdout, "Kubernetes payload %s works on %d runtime root(s)\n", *payload, len(roots))
	return err
}

func runCheckProgramLinks(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("katl-kubernetes-release check-program-links", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("runtime-root", "", "extracted KatlOS runtime root directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *root == "" {
		return errors.New("check-program-links requires --runtime-root DIR")
	}
	return kubernetesrelease.CheckProgramLinks(*root)
}

func runCheckBundle(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("katl-kubernetes-release check-bundle", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bundle := flags.String("bundle", "", "staged bundle.json")
	metadata := flags.String("metadata", "", "staged sysext metadata")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *bundle == "" || *metadata == "" {
		return errors.New("check-bundle requires --bundle FILE and --metadata FILE")
	}
	if err := kubernetesrelease.CheckStagedBundle(*bundle, *metadata); err != nil {
		return err
	}
	_, err := fmt.Fprintln(stdout, "staged Kubernetes bundle has the released form")
	return err
}

// runPromoted lists, for each maintained minor, the newest patch that released
// clients can select.
func runPromoted(args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: katl-kubernetes-release promoted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	versions, err := kubernetesrelease.Discover(ctx, &http.Client{Timeout: 30 * time.Second}, upstreamReleases, os.Getenv("GH_TOKEN"))
	if err != nil {
		return err
	}
	matrix, err := newestPromoted(versions, func(version string) error {
		_, err := kubernetescompat.ResolveAvailable(ctx, kubernetescompat.Request{KubernetesVersion: version})
		return err
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(matrix)
}

// newestPromoted walks each version back to the newest patch of its minor that
// is promoted: upstream releases one before its bundle exists.
func newestPromoted(versions []string, resolve func(string) error) (releaseMatrix, error) {
	matrix := releaseMatrix{Include: []releaseMatrixEntry{}}
	for _, version := range versions {
		cut := strings.LastIndex(version, ".")
		patch, err := strconv.Atoi(version[cut+1:])
		if cut < 0 || err != nil {
			return releaseMatrix{}, fmt.Errorf("invalid Kubernetes version %q", version)
		}
		promoted, err := newestPatch(version[:cut+1], patch, resolve)
		if err != nil {
			return releaseMatrix{}, err
		}
		if promoted != "" {
			matrix.Include = append(matrix.Include, releaseMatrixEntry{PayloadVersion: promoted})
		}
	}
	if len(matrix.Include) == 0 {
		return releaseMatrix{}, errors.New("no maintained Kubernetes minor has a promoted bundle")
	}
	return matrix, nil
}

// newestPatch returns the newest promoted patch of a minor at or below patch,
// or "" when there is none.
func newestPatch(minor string, patch int, resolve func(string) error) (string, error) {
	for ; patch >= 0; patch-- {
		candidate := minor + strconv.Itoa(patch)
		err := resolve(candidate)
		if errors.Is(err, errdef.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		return candidate, nil
	}
	return "", nil
}

// runUpgradePair prints the other end of the upgrade that qualifies a version:
// where to upgrade to it from, or what to upgrade the default version to.
func runUpgradePair(args []string, stdout, stderr io.Writer) error {
	command := args[0]
	flags := flag.NewFlagSet("katl-kubernetes-release "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	payload := flags.String("payload-version", "", "version being qualified")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || (command == "upgrade-source") != (*payload != "") {
		return errors.New("usage: katl-kubernetes-release upgrade-source --payload-version VERSION | upgrade-target")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	maintained, err := kubernetesrelease.Discover(ctx, &http.Client{Timeout: 30 * time.Second}, upstreamReleases, os.Getenv("GH_TOKEN"))
	if err != nil {
		return err
	}
	resolve := func(version string) error {
		_, err := kubernetescompat.ResolveAvailable(ctx, kubernetescompat.Request{KubernetesVersion: version})
		return err
	}
	var version string
	if command == "upgrade-source" {
		version, err = upgradeSource(*payload, maintained, resolve)
	} else {
		version, err = upgradeTarget(configbundle.DefaultKubernetesVersion, maintained, resolve)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, version)
	return err
}

// upgradeSource is the newest promoted patch below target in its minor, or in
// the previous minor when target's minor has none.
func upgradeSource(target string, maintained []string, resolve func(string) error) (string, error) {
	minor, patch, err := splitPayload(target)
	if err != nil {
		return "", err
	}
	source, err := newestPatch(fmt.Sprintf("v1.%d.", minor), patch-1, resolve)
	if err != nil || source != "" {
		return source, err
	}
	source, err = newestMaintained(minor-1, maintained, resolve)
	if err == nil && source == "" {
		err = fmt.Errorf("no promoted bundle can be upgraded to Kubernetes %s", target)
	}
	return source, err
}

// upgradeTarget is the newest promoted patch of the minor after from, else of
// from's own minor. It returns from when neither is newer.
func upgradeTarget(from string, maintained []string, resolve func(string) error) (string, error) {
	minor, patch, err := splitPayload(from)
	if err != nil {
		return "", err
	}
	next, err := newestMaintained(minor+1, maintained, resolve)
	if err != nil || next != "" {
		return next, err
	}
	same, err := newestMaintained(minor, maintained, resolve)
	if err != nil {
		return "", err
	}
	if same != "" {
		if _, newest, err := splitPayload(same); err != nil || newest > patch {
			return same, err
		}
	}
	return from, nil
}

func newestMaintained(minor int, maintained []string, resolve func(string) error) (string, error) {
	for _, version := range maintained {
		found, patch, err := splitPayload(version)
		if err != nil {
			return "", err
		}
		if found == minor {
			return newestPatch(fmt.Sprintf("v1.%d.", minor), patch, resolve)
		}
	}
	return "", nil
}

func splitPayload(version string) (minor, patch int, err error) {
	match := payloadPattern.FindStringSubmatch(version)
	if match == nil || match[1] != "1" {
		return 0, 0, fmt.Errorf("invalid Kubernetes version %q", version)
	}
	minor, err = strconv.Atoi(match[2])
	if err != nil {
		return 0, 0, err
	}
	patch, err = strconv.Atoi(match[3])
	return minor, patch, err
}

// runFetchPayload extracts the files of a promoted bundle, fetched as a node
// fetches it.
func runFetchPayload(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("katl-kubernetes-release fetch-payload", flag.ContinueOnError)
	flags.SetOutput(stderr)
	version := flags.String("payload-version", "", "exact stable Kubernetes version")
	output := flags.String("output", "", "directory to extract the payload into")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *version == "" || *output == "" {
		return errors.New("fetch-payload requires --payload-version VERSION and --output DIR")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	entry, err := kubernetescompat.ResolveAvailable(ctx, kubernetescompat.Request{KubernetesVersion: *version})
	if err != nil {
		return err
	}
	image, err := kubernetesbundle.ParseImageReference(entry.Bundle)
	if err != nil {
		return err
	}
	cache, err := os.MkdirTemp("", "katl-kubernetes-payload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	staged, err := kubernetesbundle.FetchAndStage(ctx, kubernetesbundle.Request{
		PayloadVersion: *version, Source: payloadbundle.Source(image), Ref: entry.Bundle,
		CacheDir: cache, RuntimeInterface: "katl-runtime-1", Architecture: "x86_64",
	})
	if err != nil {
		return err
	}
	return sysextimage.Extract(ctx, staged.SysextPath, *output)
}
