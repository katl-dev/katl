package extensionbuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// epoch is the timestamp of every inode in an image and of the bundle, fixed
// so that the same inputs and mkfs.erofs produce the same bytes on any host.
const epoch = "0"

// producerArgs are the mkfs.erofs options of the extension image profile:
// 4096-byte blocks on every build host, the fixed timestamp on every inode, a
// cleared UUID and root ownership, and nothing that enables compression,
// chunks, extra devices, fragments or 48-bit layout.
var producerArgs = []string{"--quiet", "-b4096", "-T" + epoch, "--all-time", "-Uclear", "--all-root"}

// MakeImage writes the EROFS image at path from a tar entry stream, using the
// extension image profile plus any extra options. The stream carries all
// metadata, so mkfs imports nothing from the build host. Callers other than
// the builder add options only to produce deliberately out-of-profile images
// for conformance tests.
func MakeImage(ctx context.Context, mkfs, path string, entries io.Reader, extra ...string) error {
	args := append(append([]string{}, producerArgs...), extra...)
	args = append(args, "--tar=f", path)
	cmd := exec.CommandContext(ctx, mkfs, args...)
	cmd.Stdin = entries
	cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH="+epoch)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.erofs %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}
