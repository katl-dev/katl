// Package rpmdir prepares RPM directories that mkosi reads as package
// directories.
package rpmdir

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"time"
)

// Pin sets the modification time of the RPM at path to a time derived from its
// content. mkosi's image cache manifest records each package-directory file by
// name and modification time and never reads the content, so the time carries
// the content identity: identical RPMs match across checkouts and runners, and
// an RPM rebuilt under the same name, as when a spec or toolchain changes at
// one upstream version, does not match a cached image that holds the old one.
func Pin(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	pinned := pinnedTime(hash.Sum(nil))
	return os.Chtimes(path, pinned, pinned)
}

// pinnedTime maps a content digest to a modification time. The seconds use 30
// bits of the digest and stay in 1970 to 2004, well below 2^31-1, because a
// filesystem whose timestamps end in 2038 clamps larger values to one time and
// would give many different RPMs the same one.
func pinnedTime(sum []byte) time.Time {
	seconds := 1 + int64(binary.BigEndian.Uint32(sum[:4])>>2)
	nanoseconds := int64(binary.BigEndian.Uint32(sum[4:8])) % int64(time.Second)
	return time.Unix(seconds, nanoseconds)
}
