package efiboot

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

// bootctlTimeout bounds a firmware variable write, which can stall on a
// firmware that is slow to commit NVRAM.
const bootctlTimeout = 30 * time.Second

// SetDefault points LoaderEntryDefault at the loader entry's basename.
func SetDefault(root, entry string) error {
	if entryID(entry) == "" {
		return fmt.Errorf("set EFI default: loader entry is required")
	}
	return bootctl(root, "set-default", entryID(entry))
}

// SetOneShot points LoaderEntryOneShot at the loader entry's basename. An
// empty entry clears the variable.
func SetOneShot(root, entry string) error {
	return bootctl(root, "set-oneshot", entryID(entry))
}

// SetLoaderDefault records entry's basename as the default in the loader.conf
// of the ESP under root, keeping the file's other settings. systemd-boot reads
// it when LoaderEntryDefault names no entry, as after the firmware variables
// are cleared or replaced.
//
// vfat does not promise that this replacement is atomic, unlike the writes that
// name new files. A power cut during it can leave loader.conf unreadable. That
// changes nothing while LoaderEntryDefault is set, and the next call replaces
// the file.
func SetLoaderDefault(root, entry string) error {
	path, current, config, err := loaderDefaultConfig(root, entry)
	if err != nil {
		return err
	}
	if bytes.Equal(config, current) {
		return nil
	}
	if err := persistedrecord.WriteFileAtomic(path, config, 0o644); err != nil {
		return fmt.Errorf("set loader.conf default: %w", err)
	}
	return nil
}

// LoaderDefaultRecorded reports whether SetLoaderDefault would leave the ESP
// under root unchanged, for a caller that cannot write it.
func LoaderDefaultRecorded(root, entry string) bool {
	_, current, config, err := loaderDefaultConfig(root, entry)
	return err == nil && bytes.Equal(config, current)
}

// loaderDefaultConfig returns loader.conf as it is and as it has to be for
// entry to be its default.
func loaderDefaultConfig(root, entry string) (path string, current, config []byte, err error) {
	id := entryID(entry)
	if id == "" {
		return "", nil, nil, fmt.Errorf("set loader.conf default: loader entry is required")
	}
	path = filepath.Join(root, "efi", "loader", "loader.conf")
	// A file that cannot be read counts as no file, so that it is replaced
	// rather than keeping a default that nothing can check.
	if current, err = os.ReadFile(path); err != nil {
		current = nil
	}

	for line := range bytes.Lines(current) {
		if fields := bytes.Fields(line); len(fields) > 0 && string(fields[0]) == "default" {
			continue
		}
		config = append(config, line...)
	}
	if len(config) > 0 && config[len(config)-1] != '\n' {
		config = append(config, '\n')
	}
	return path, current, fmt.Appendf(config, "default %s\n", id), nil
}

func entryID(entry string) string {
	if entry == "" {
		return ""
	}
	return filepath.Base(entry)
}

func bootctl(root, verb, entry string) error {
	args := []string{}
	if root != "" && filepath.Clean(root) != "/" {
		args = append(args, "--esp-path="+filepath.Join(root, "efi"))
	}
	args = append(args, verb, entry)
	ctx, cancel := context.WithTimeout(context.Background(), bootctlTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "bootctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("bootctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}
