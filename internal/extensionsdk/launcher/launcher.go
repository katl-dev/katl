// Package launcher starts the extension SDK image for the author commands. It
// owns which image runs and what that container can reach; extensionsdk owns
// the commands that run inside it, and the caller owns flags and the version it
// was released as.
package launcher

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
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// resolveTimeout bounds each registry request that resolves the SDK.
const resolveTimeout = 30 * time.Second

// SDK runs the extension SDK image for the author commands. Every author
// command goes through the image, and the workspace chooses which, so that two
// authors and a workflow build the same bytes from one commit. A tool older or
// newer than the SDK runs the builder that SDK was released with, as long as the
// image declares the contract this launcher speaks.
type SDK struct {
	// version is the calling tool's release version, which names the SDK tag
	// when the workspace names none.
	version string
	// override is the --sdk reference by digest, which replaces both for one
	// command and is never written to the workspace.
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

// New returns the SDK for the author commands of one workspace. version is the
// calling tool's own release version, and override is the --sdk reference, or
// empty to run the SDK that the workspace file names, or without one the SDK of
// that release.
func New(version, workspace, override string) SDK {
	return SDK{
		version:   version,
		override:  override,
		workspace: workspace,
		uid:       os.Getuid(),
		gid:       os.Getgid(),
		lookPath:  exec.LookPath,
		resolve: func(ctx context.Context, reference string) (string, error) {
			return payloadbundle.ResolveTag(ctx, reference, &http.Client{Timeout: resolveTimeout})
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

// MountTarget makes the file that --target names readable to the SDK, read-only.
func (s *SDK) MountTarget(path string) error {
	target, err := targetImage(path)
	if err != nil {
		return err
	}
	s.target = target
	return nil
}

// Start runs one author command in the SDK and relays its output.
func (s SDK) Start(ctx context.Context, command extensionsdk.Command, stdout, stderr io.Writer) error {
	// The image is selected and validated first: a bad --sdk or a tool with
	// no SDK is refused the same way on a host with or without an engine.
	selected, err := s.image(ctx)
	if err != nil {
		return err
	}
	image := selected.image
	engine, err := s.engine()
	if err != nil {
		return err
	}
	if err := s.require(ctx, engine, selected, stderr); err != nil {
		return err
	}
	user, err := s.user(ctx, engine)
	if err != nil {
		return err
	}
	for _, verb := range phases(command.Verb) {
		phase := command
		phase.Verb = verb
		if verb == "build" {
			// The bundle records the SDK that built it.
			phase.SDK = image
		}
		if err := s.prepare(verb, command.Name); err != nil {
			return err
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
	// A new workspace records the SDK that made its first extension. An
	// override selected no version, so there is nothing to record for it.
	if command.Verb == "new" {
		return s.record(selected.pin, stdout, stderr)
	}
	return nil
}

// record writes the workspace file when the workspace has none.
func (s SDK) record(pin extensionsdk.SDKPin, stdout, stderr io.Writer) error {
	if s.override != "" {
		fmt.Fprintf(stderr, "%s was not written: --sdk applies to this command only\n", extensionsdk.WorkspaceFile)
		return nil
	}
	created, err := extensionsdk.CreateWorkspaceConfig(s.workspace, pin)
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(stdout, "created %s\n", extensionsdk.WorkspaceFile)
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

// prepare makes ready the workspace directories that one phase writes or that
// the engine mounts for it. A symbolic link on the way would mount or write its
// target instead, so a workspace must not choose, through one, what a build
// script can read or write.
func (s SDK) prepare(verb, name string) error {
	if verb != "fetch" && verb != "compile" {
		return nil
	}
	if err := systemextensionbundle.ValidateID(name); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.workspace)
	if err != nil {
		return err
	}
	defer root.Close()

	if err := s.directory(root, extensionsdk.InputsDirectory(name), true); err != nil {
		return err
	}
	if verb == "fetch" {
		return nil
	}
	if err := s.directory(root, extensionsdk.ExtensionDirectory(name), false); err != nil {
		return err
	}
	return s.directory(root, extensionsdk.CompiledDirectory(name), true)
}

// directory checks that every component of the workspace path relative is a
// real directory, making the missing ones when create is set.
func (s SDK) directory(root *os.Root, relative string, create bool) error {
	path := ""
	for _, part := range strings.Split(filepath.ToSlash(relative), "/") {
		path = filepath.Join(path, part)
		if create {
			if err := root.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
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
func (s SDK) engine() (string, error) {
	for _, name := range []string{"podman", "docker"} {
		if _, err := s.lookPath(name); err == nil {
			return name, nil
		}
	}
	return "", errors.New("the extension SDK runs in a container: install podman or docker, then run this command again")
}

// selection is the SDK image that one command runs, by digest, and the release
// it came from. The pin is empty for an override.
type selection struct {
	image string
	pin   extensionsdk.SDKPin
}

// image selects the SDK once for a command: the override, else the release that
// the workspace file names, else the tool's own. A digest in the workspace file
// selects the image; a version alone is resolved by its tag, here, and the
// digest is what runs, so the image cannot change under a command.
func (s SDK) image(ctx context.Context) (selection, error) {
	if s.override != "" {
		if !extensionsdk.IsImage(s.override) {
			return selection{}, fmt.Errorf("--sdk must name %s@sha256:DIGEST; a tag can move", extensionsdk.Repository)
		}
		return selection{image: s.override}, nil
	}
	config, err := extensionsdk.ReadWorkspaceConfig(s.workspace)
	if err != nil {
		return selection{}, err
	}
	pin := config.SDK
	if pin.Version == "" {
		parsed, err := releaseversion.Parse(s.version)
		if err != nil || !parsed.IsPublished() {
			return selection{}, fmt.Errorf("katl-extension %s is not a release, so it has no published extension SDK; pass --sdk %s@sha256:DIGEST to use one",
				s.version, extensionsdk.Repository)
		}
		pin.Version = s.version
	}
	if pin.Digest == "" {
		digest, err := s.resolve(ctx, extensionsdk.Repository+":"+pin.Version)
		if err != nil {
			return selection{}, fmt.Errorf("find the extension SDK for %s; check network access to ghcr.io and run this command again: %w", pin.Version, err)
		}
		pin.Digest = digest
	}
	return selection{image: extensionsdk.Repository + "@" + pin.Digest, pin: pin}, nil
}

// require pulls the image when the engine lacks it and refuses one that
// declares another contract than this launcher speaks. No container has started
// when it does.
func (s SDK) require(ctx context.Context, engine string, selected selection, stderr io.Writer) error {
	image := selected.image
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
	got := strings.TrimSpace(label)
	if got == extensionsdk.ContractVersion {
		return nil
	}
	// Installing the release already running would not help.
	if version := selected.pin.Version; version != "" && version != s.version {
		return fmt.Errorf("the extension SDK %s declares contract %q, but katl-extension %s speaks contract %s; install katl-extension %s",
			version, got, s.version, extensionsdk.ContractVersion, version)
	}
	return fmt.Errorf("the extension SDK %s declares contract %q, but katl-extension %s speaks contract %s; install the katl-extension release that matches the SDK, or select an SDK with contract %s",
		image, got, s.version, extensionsdk.ContractVersion, extensionsdk.ContractVersion)
}

// user returns the engine's user options so files the SDK writes belong to
// the author: podman maps the author to itself, rootless docker already
// does, and a rootful docker runs the container as the author's IDs.
func (s SDK) user(ctx context.Context, engine string) ([]string, error) {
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
// is removed when it exits. A build's later phases have no network. The build
// script's sees of the workspace only its extension's directory and the entry's
// sources, both read-only, and the directory it installs into, so that what it
// can read is what the bundle's fingerprint covers.
// SELinux labels are disabled for the run instead of relabeling the author's
// files.
func (s SDK) runArgs(user []string, image string, command extensionsdk.Command) []string {
	args := []string{"run", "--rm", "--cap-drop=all", "--security-opt=no-new-privileges", "--security-opt=label=disable"}
	if command.Verb == "compile" || command.Verb == "build" {
		args = append(args, "--network=none")
	}
	args = append(args, user...)
	if command.Verb == "compile" {
		mount := func(host, inside, options string) {
			args = append(args, "--volume", filepath.Join(s.workspace, host)+":"+path.Join(extensionsdk.Workspace, filepath.ToSlash(inside))+options)
		}
		extension, compiled := extensionsdk.ExtensionDirectory(command.Name), extensionsdk.CompiledDirectory(command.Name)
		mount(extension, extension, ":ro")
		mount(extensionsdk.InputsDirectory(command.Name), extensionsdk.SourcesDirectory(), ":ro")
		mount(compiled, compiled, "")
	} else {
		args = append(args, "--volume", s.workspace+":"+extensionsdk.Workspace)
	}
	if s.target != "" {
		args = append(args, "--volume", s.target+":"+extensionsdk.Target+":ro")
	}
	args = append(args, "--workdir", extensionsdk.Workspace, image)
	return append(args, command.Args()...)
}

// targetImage returns the absolute path of the file --target names, which the
// launcher mounts for the SDK to read. The SDK decides whether it is a KatlOS
// image.
func targetImage(path string) (string, error) {
	refuse := func(cause error) (string, error) {
		return "", fmt.Errorf("--target must name a readable KatlOS install or upgrade image file, for example --target katlos-install-2026.11.9-x86_64.squashfs: %w", cause)
	}
	if path == "" {
		return refuse(errors.New("--target is not set"))
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return refuse(err)
	}
	// Stat comes first: opening a named pipe would block.
	info, err := os.Stat(absolute)
	if err != nil {
		return refuse(err)
	}
	if !info.Mode().IsRegular() {
		return refuse(fmt.Errorf("%s is not a regular file", absolute))
	}
	file, err := os.Open(absolute)
	if err != nil {
		return refuse(err)
	}
	file.Close()
	return absolute, nil
}
