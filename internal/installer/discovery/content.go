package discovery

import (
	"slices"
	"strings"
)

// SignatureLUKS is the filesystem signature of a LUKS container.
const SignatureLUKS = "crypto_LUKS"

// Content is what a partition holds, as far as Katl can use it.
type Content string

const (
	// ContentUninitialised is a partition with no signature and nothing opened
	// on it.
	ContentUninitialised Content = "uninitialised"
	ContentFilesystem    Content = "filesystem"
	// ContentLocked is a LUKS2 partition with no open mapping.
	ContentLocked Content = "locked"
	// ContentUnlocked is a LUKS2 partition with an open crypt mapping.
	ContentUnlocked Content = "unlocked"
	// ContentUnsupported is a container Katl cannot use, such as LUKS1, an LVM
	// or RAID member, or a mapping on a partition with no signature.
	ContentUnsupported Content = "unsupported"
)

// PartitionContent classifies a partition. Only an uninitialised partition
// holds nothing that formatting it would destroy.
func PartitionContent(partition BlockDevice) Content {
	signature := partition.FilesystemSignature
	switch {
	case signature == SignatureLUKS && partition.FilesystemVersion == "2":
		if slices.ContainsFunc(partition.Partitions, func(child BlockDevice) bool { return child.Type == DeviceCrypt }) {
			return ContentUnlocked
		}
		return ContentLocked
	case signature == SignatureLUKS, signature == "BitLocker", strings.HasSuffix(signature, "_member"):
		return ContentUnsupported
	case signature != "":
		return ContentFilesystem
	case len(partition.Partitions) > 0:
		return ContentUnsupported
	default:
		return ContentUninitialised
	}
}
