package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// extensionSDKResolveTimeout bounds each registry request that resolves the SDK.
const extensionSDKResolveTimeout = 30 * time.Second

// sdkReference is the only form --sdk accepts: the SDK repository and a full digest.
var sdkReference = regexp.MustCompile("^" + regexp.QuoteMeta(extensionsdk.Repository) + "@sha256:[0-9a-f]{64}$")

// extensionSDK runs the extension SDK image for the author commands. Every
// author command goes through the image, so a katlctl older or newer than
// the SDK runs the builder it was released with, as long as the image
// declares the contract this launcher speaks.
type extensionSDK struct {
	// version is katlctl's own release version, which names the SDK tag.
	version string
	// override is the --sdk reference by digest, which replaces the version.
	override string
	// workspace is the directory mounted at extensionsdk.Workspace.
	workspace string
	// target is the file mounted read-only at extensionsdk.Target, set only for
	// a command that reads one.
	target   string
	uid, gid int

	lookPath func(name string) (string, error)
	resolve  func(ctx context.Context, tagReference string) (digest string, err error)
	output   func(ctx context.Context, name string, args ...string) (string, error)
	run      func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error
}

func newExtensionSDK(workspace, override string) extensionSDK {
	return extensionSDK{
		version:   version,
		override:  override,
		workspace: workspace,
		uid:       os.Getuid(),
		gid:       os.Getgid(),
		lookPath:  exec.LookPath,
		resolve: func(ctx context.Context, reference string) (string, error) {
			return payloadbundle.ResolveTag(ctx, reference, &http.Client{Timeout: extensionSDKResolveTimeout})
		},
		output: func(ctx context.Context, name string, args ...string) (string, error) {
			var stdout, stderr bytes.Buffer
			command := exec.CommandContext(ctx, name, args...)
			command.Stdout, command.Stderr = &stdout, &stderr
			if err := command.Run(); err != nil {
				return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
			}
			return stdout.String(), nil
		},
		run: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			command := exec.CommandContext(ctx, name, args...)
			command.Stdout, command.Stderr = stdout, stderr
			return command.Run()
		},
	}
}

// Start runs one author command in the SDK and relays its output.
func (s extensionSDK) Start(ctx context.Context, command extensionsdk.Command, stdout, stderr io.Writer) error {
	// The image is selected and validated first: a bad --sdk or a katlctl with
	// no SDK is refused the same way on a host with or without an engine.
	image, err := s.image(ctx)
	if err != nil {
		return err
	}
	engine, err := s.engine()
	if err != nil {
		return err
	}
	if err := s.require(ctx, engine, image, stderr); err != nil {
		return err
	}
	user, err := s.user(ctx, engine)
	if err != nil {
		return err
	}
	for _, verb := range phases(command.Verb) {
		phase := command
		phase.Verb = verb
		if verb == "compile" {
			if err := s.prepareCompiled(command.Name); err != nil {
				return err
			}
		}
		err = s.run(ctx, engine, s.runArgs(user, image, phase), stdout, stderr)
		// The SDK has already reported why it failed; name what exited.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.Exited() {
			return fmt.Errorf("extension SDK %s exited with status %d", command.Verb, exit.ExitCode())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// phases are the SDK commands that one author command runs, each in its own
// container. A build downloads with network and then, without it, runs the
// recipe's build script and packs what it installed. The script's container is
// gone before anything is packed.
func phases(verb string) []string {
	if verb == "build" {
		return []string{"fetch", "compile", "build"}
	}
	return []string{verb}
}

// prepareCompiled makes the directory that the engine mounts writable for a
// build script. A symbolic link on the way would mount its target instead, so a
// workspace must not choose what the script can write through one.
func (s extensionSDK) prepareCompiled(name string) error {
	if err := systemextensionbundle.ValidateID(name); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	path := ""
	for _, part := range strings.Split(filepath.ToSlash(extensionsdk.CompiledDirectory(name)), "/") {
		path = filepath.Join(path, part)
		if err := root.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s must be a directory, not a link or a file; remove it and build again", filepath.Join(s.workspace, path))
		}
	}
	return nil
}

// engine prefers podman, which runs rootless by default, over docker.
func (s extensionSDK) engine() (string, error) {
	for _, name := range []string{"podman", "docker"} {
		if _, err := s.lookPath(name); err == nil {
			return name, nil
		}
	}
	return "", errors.New("the extension SDK runs in a container: install podman or docker, then run this command again")
}

// image names the SDK by digest. The version's tag is resolved once here and
// the digest is what runs, so the image cannot change under a command.
func (s extensionSDK) image(ctx context.Context) (string, error) {
	if s.override != "" {
		if !sdkReference.MatchString(s.override) {
			return "", fmt.Errorf("--sdk must name %s@sha256:DIGEST; a tag can move", extensionsdk.Repository)
		}
		return s.override, nil
	}
	parsed, err := releaseversion.Parse(s.version)
	if err != nil || (!parsed.IsFinal() && parsed.Stage != releaseversion.Candidate) {
		return "", fmt.Errorf("this katlctl (%s) is not a release, so it has no published extension SDK; pass --sdk %s@sha256:DIGEST to use one",
			s.version, extensionsdk.Repository)
	}
	digest, err := s.resolve(ctx, extensionsdk.Repository+":"+s.version)
	if err != nil {
		return "", fmt.Errorf("find the extension SDK for %s; check network access to ghcr.io and run this command again: %w", s.version, err)
	}
	return extensionsdk.Repository + "@" + digest, nil
}

// require pulls the image when the engine lacks it and refuses one that
// declares another contract than this launcher speaks.
func (s extensionSDK) require(ctx context.Context, engine, image string, stderr io.Writer) error {
	inspect := []string{"image", "inspect", "--format", `{{ index .Config.Labels "` + extensionsdk.ContractLabel + `" }}`, image}
	label, err := s.output(ctx, engine, inspect...)
	if err != nil {
		fmt.Fprintf(stderr, "pulling %s\n", image)
		if err := s.run(ctx, engine, []string{"pull", image}, stderr, stderr); err != nil {
			return fmt.Errorf("pull the extension SDK %s; check network access to ghcr.io: %w", image, err)
		}
		if label, err = s.output(ctx, engine, inspect...); err != nil {
			return err
		}
	}
	if got := strings.TrimSpace(label); got != extensionsdk.ContractVersion {
		return fmt.Errorf("the extension SDK %s declares contract %q, but this katlctl speaks contract %s; install the katlctl release that matches the SDK, or select an SDK with contract %s",
			image, got, extensionsdk.ContractVersion, extensionsdk.ContractVersion)
	}
	return nil
}

// user returns the engine's user options so files the SDK writes belong to
// the author: podman maps the author to itself, rootless docker already
// does, and a rootful docker runs the container as the author's IDs.
func (s extensionSDK) user(ctx context.Context, engine string) ([]string, error) {
	if engine == "podman" {
		return []string{"--userns=keep-id"}, nil
	}
	options, err := s.output(ctx, engine, "info", "--format", "{{ .SecurityOptions }}")
	if err != nil {
		return nil, err
	}
	if strings.Contains(options, "rootless") {
		return nil, nil
	}
	return []string{"--user", strconv.Itoa(s.uid) + ":" + strconv.Itoa(s.gid)}, nil
}

// runArgs is the engine's argv for one SDK command. The container sees only the
// workspace and the read-only target when one is set, has no capabilities, and
// is removed when it exits. A build's later phases have no network, and the
// build script's sees the workspace read-only except for what it installs.
// SELinux labels are disabled for the run instead of relabeling the author's
// files.
func (s extensionSDK) runArgs(user []string, image string, command extensionsdk.Command) []string {
	args := []string{"run", "--rm", "--cap-drop=all", "--security-opt=no-new-privileges", "--security-opt=label=disable"}
	if command.Verb == "compile" || command.Verb == "build" {
		args = append(args, "--network=none")
	}
	args = append(args, user...)
	if command.Verb == "compile" {
		compiled := extensionsdk.CompiledDirectory(command.Name)
		args = append(args,
			"--volume", s.workspace+":"+extensionsdk.Workspace+":ro",
			"--volume", filepath.Join(s.workspace, compiled)+":"+path.Join(extensionsdk.Workspace, filepath.ToSlash(compiled)))
	} else {
		args = append(args, "--volume", s.workspace+":"+extensionsdk.Workspace)
	}
	if s.target != "" {
		args = append(args, "--volume", s.target+":"+extensionsdk.Target+":ro")
	}
	args = append(args, "--workdir", extensionsdk.Workspace, image)
	return append(args, command.Args()...)
}
