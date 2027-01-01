package extensionbuild

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
)

// CompiledDirectory is what Compile writes for the extension whose directory is
// called name. A sandbox that runs Compile needs no other path writable.
func CompiledDirectory(buildDirectory, name string) string {
	return filepath.Join(buildDirectory, "compiled", name)
}

// compiledFingerprint holds the fingerprint of the inputs that filled an
// entry's DESTDIR.
func compiledFingerprint(request BuildRequest, entry Entry) string {
	return compiledEntry(request, entry) + ".fingerprint"
}

// compiledFrom refuses a DESTDIR that the build script filled from other inputs
// than fingerprint names, such as a file edited while the script ran.
func compiledFrom(request BuildRequest, entry Entry, fingerprint string) error {
	recorded, err := os.ReadFile(compiledFingerprint(request, entry))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if string(recorded) != fingerprint {
		return fmt.Errorf("version %s: %s changed after its build script ran; build again", entry.Version, request.Directory)
	}
	return nil
}

// compiledEntry is the DESTDIR of an entry's last successful build script.
func compiledEntry(request BuildRequest, entry Entry) string {
	return filepath.Join(CompiledDirectory(request.BuildDirectory, filepath.Base(request.Directory)), entry.Tag())
}

// Compile runs the recipe's build script on the unpacked source and keeps what
// it installs under DESTDIR for Build. A recipe without a script has nothing to
// compile. The script is recipe code with the caller's authority: the caller
// must run Compile where the script can reach no network and can write nothing
// but CompiledDirectory and scratch, whose contents Compile replaces.
func Compile(ctx context.Context, request BuildRequest, scratch string, output io.Writer) error {
	recipe, entry, err := ReadEntry(request.Directory, request.Version)
	if err != nil || recipe.Build == nil {
		return err
	}
	_, _, sources, err := fetched(request)
	if err != nil {
		return err
	}

	script, err := filepath.Abs(filepath.Join(request.Directory, recipe.Build.Script))
	if err != nil {
		return err
	}
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("build: %s is not a file in the extension's directory", recipe.Build.Script)
	}
	scratch, err = filepath.Abs(scratch)
	if err != nil {
		return err
	}
	sourceDirectory := filepath.Join(scratch, "source")
	if err := os.RemoveAll(sourceDirectory); err != nil {
		return err
	}
	// Taken before the script runs, so that a later edit cannot be recorded as
	// what it compiled.
	fingerprint, err := Fingerprint(request.Directory, recipe, entry)
	if err != nil {
		return err
	}
	root, err := unpack(sources[recipe.Build.Sources[0]], sourceDirectory)
	if err != nil {
		return fmt.Errorf("unpack source %s: %w", recipe.Build.Sources[0], err)
	}

	// Only a script that succeeds leaves a DESTDIR where Build looks for one.
	destination, err := filepath.Abs(compiledEntry(request, entry))
	if err != nil {
		return err
	}
	partial := destination + ".partial"
	stamp := compiledFingerprint(request, entry)
	for _, stale := range []string{destination, partial, stamp} {
		if err := os.RemoveAll(stale); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(partial, 0o755); err != nil {
		return err
	}

	command := exec.CommandContext(ctx, "sh", script)
	command.Dir = root
	command.Stdout, command.Stderr = output, output
	// The environment is built here so that the author's cannot change the
	// result.
	command.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + scratch,
		"LC_ALL=C",
		"TZ=UTC",
		"SOURCE_DATE_EPOCH=" + strconv.FormatInt(buildTime.Unix(), 10),
		"SOURCE_DIR=" + root,
		"DESTDIR=" + partial,
	}
	if err := command.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.Exited() {
			return fmt.Errorf("%s %s: %s exited with status %d", recipe.Name, entry.Tag(), recipe.Build.Script, exit.ExitCode())
		}
		return fmt.Errorf("%s %s: %s: %w", recipe.Name, entry.Tag(), recipe.Build.Script, err)
	}
	if err := os.Rename(partial, destination); err != nil {
		return err
	}
	// The script could have left a link here, which a write would follow.
	if err := os.RemoveAll(stamp); err != nil {
		return err
	}
	return os.WriteFile(stamp, []byte(fingerprint), 0o644)
}

// unpack extracts a tar source into directory, which must not exist, and
// returns the source's root: the archive's single top-level directory when it
// has one. Nothing is written outside directory, and modification times are
// kept because build systems compare them.
func unpack(file, directory string) (string, error) {
	reader, closer, err := openArchive(file)
	if err != nil {
		return "", err
	}
	defer closer.Close()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read archive: %w", err)
		}
		if err := extract(root, header, reader); err != nil {
			return "", fmt.Errorf("archive member %q: %w", header.Name, err)
		}
	}

	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", err
	}
	if len(entries) == 1 && entries[0].IsDir() {
		return filepath.Join(directory, entries[0].Name()), nil
	}
	return directory, nil
}

func extract(root *os.Root, header *tar.Header, body io.Reader) error {
	name := path.Clean(header.Name)
	if header.Typeflag == tar.TypeXGlobalHeader || name == "." {
		return nil
	}
	if header.Typeflag == tar.TypeDir {
		return root.MkdirAll(name, 0o755)
	}
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	// A later member replaces an earlier one and never writes through it.
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	switch header.Typeflag {
	case tar.TypeSymlink:
		return root.Symlink(header.Linkname, name)
	case tar.TypeLink:
		return root.Link(path.Clean(header.Linkname), name)
	case tar.TypeReg, tar.TypeGNUSparse:
		mode := fs.FileMode(0o644)
		if header.Mode&0o111 != 0 {
			mode = 0o755
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, body)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		return root.Chtimes(name, header.ModTime, header.ModTime)
	default:
		return errors.New("only files, directories and links can be unpacked")
	}
}
