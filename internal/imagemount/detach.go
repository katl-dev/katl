package imagemount

import "context"

// Detach removes mountPoint from the tree at once and releases the image when
// its last user closes it. Processes may still run from it, so the caller must
// keep the image and must not treat the mount as released: DissectUnmount proves
// that.
func Detach(ctx context.Context, commands CommandRunner, mountPoint string) error {
	return commands.Run(ctx, "umount", "--lazy", mountPoint)
}
