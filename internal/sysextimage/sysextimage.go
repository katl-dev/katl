// Package sysextimage reads the file system of a system extension image
// without mounting it or elevating privileges. Build and test hosts use it,
// and so does node-side bundle inspection: extensionimage.Open calls
// HasPartitionTable to refuse partitioned images.
//
// It owns partition-table detection, GPT root partition selection and
// unprivileged extraction; internal/kernelmodule mounts kernel-extension
// sysexts with systemd-dissect for depmod, which is a different contract.
package sysextimage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"slices"
)

// rootX86_64 is the discoverable-partitions type GUID
// 4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709 in its on-disk mixed-endian form.
var rootX86_64 = [16]byte{0xe3, 0xbc, 0x68, 0x4f, 0xcd, 0xe8, 0xb1, 0x4d, 0x96, 0xe7, 0xfb, 0xca, 0xf9, 0x84, 0xb7, 0x09}

// An image file carries no logical sector size, so the GPT header is looked
// for at LBA 1 for each size images are written with.
var sectorSizes = [...]int64{512, 4096}

// Extract writes the files of image's one x86-64 root partition into dir,
// creating dir and replacing files already there.
func Extract(ctx context.Context, image, dir string) error {
	fsck, err := extractor(ctx)
	if err != nil {
		return err
	}

	file, err := os.Open(image)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	root, err := RootPartition(file, info.Size())
	if err != nil {
		return fmt.Errorf("%s: %w", image, err)
	}

	// The partition is copied out because older fsck.erofs, such as Ubuntu
	// 24.04's 1.7, cannot read a file system at an offset.
	part, err := os.CreateTemp("", "katl-sysext-root-*.erofs")
	if err != nil {
		return err
	}
	defer os.Remove(part.Name())
	copied, err := io.Copy(part, root)
	closeErr := part.Close()
	if err != nil {
		return fmt.Errorf("copy root partition of %s: %w", image, err)
	}
	if closeErr != nil {
		return closeErr
	}
	if copied != root.Size() {
		return fmt.Errorf("%s: root partition extends past the end of the image", image)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, fsck, "--extract="+dir, "--overwrite", "--no-preserve", part.Name())
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("extract root partition of %s: %w: %s", image, err, output)
	}
	return nil
}

// CheckExtractor reports why this host cannot run Extract, or nil if it can.
func CheckExtractor(ctx context.Context) error {
	_, err := extractor(ctx)
	return err
}

func extractor(ctx context.Context) (string, error) {
	path, err := exec.LookPath("fsck.erofs")
	if err != nil {
		return "", fmt.Errorf("fsck.erofs is required to read system extension images; install erofs-utils: %w", err)
	}
	// fsck.erofs predates --extract, and a version without it would only
	// reject the option once the image had been copied.
	output, _ := exec.CommandContext(ctx, path, "--help").CombinedOutput()
	if !bytes.Contains(output, []byte("--extract")) {
		return "", fmt.Errorf("%s cannot extract images; install an erofs-utils whose fsck.erofs supports --extract", path)
	}
	return path, nil
}

// HasPartitionTable detects MBR, GPT and Apple Partition Map headers.
// GPT and Apple Partition Map detection do not traverse the partition entries.
func HasPartitionTable(r io.ReaderAt, imageSize int64) (bool, error) {
	if imageSize < 0 {
		return false, fmt.Errorf("negative image size %d", imageSize)
	}
	image := io.NewSectionReader(r, 0, imageSize)
	var mbr [512]byte
	if _, err := image.ReadAt(mbr[:], 0); err != nil {
		if errors.Is(err, io.EOF) && imageSize < int64(len(mbr)) {
			return false, nil
		}
		return false, err
	}
	if mbr[510] == 0x55 && mbr[511] == 0xaa {
		for entry := range slices.Chunk(mbr[446:510], 16) {
			if entry[4] != 0 && binary.LittleEndian.Uint32(entry[12:16]) != 0 {
				return true, nil
			}
		}
	}
	if found, err := hasApplePartitionMap(image, mbr[:]); found || err != nil {
		return found, err
	}
	header, _, err := gptHeader(image, false)
	return header != nil, err
}

func hasApplePartitionMap(image *io.SectionReader, firstSector []byte) (bool, error) {
	be := binary.BigEndian
	if be.Uint16(firstSector[:2]) != 0x4552 { // Driver Descriptor Record, "ER".
		return false, nil
	}
	block := int64(be.Uint16(firstSector[2:4]))
	// Any block size with a map signature inside the image is detected. That
	// is deliberately wider than the current kernel and libblkid, which both
	// reject block sizes under 512: Katl only refuses partitioned images, so
	// a wider match fails closed. A zero size would read the descriptor.
	if block == 0 || block+2 > image.Size() {
		return false, nil
	}
	// The first map entry is at block 1. Its signature is enough to identify
	// the format once the descriptor has been checked.
	var signature [2]byte
	if _, err := image.ReadAt(signature[:], block); err != nil {
		return false, fmt.Errorf("read Apple Partition Map: %w", err)
	}
	return signature == [2]byte{'P', 'M'} || signature == [2]byte{'T', 'S'}, nil
}

// RootPartition returns a section bounded to the one x86-64 root partition
// in the GPT of r, an image of imageSize bytes.
func RootPartition(r io.ReaderAt, imageSize int64) (*io.SectionReader, error) {
	if imageSize < 0 {
		return nil, fmt.Errorf("negative image size %d", imageSize)
	}
	image := io.NewSectionReader(r, 0, imageSize)
	header, sector, err := gptHeader(image, true)
	if err != nil {
		return nil, err
	}
	if header == nil {
		return nil, errors.New("no GPT partition table")
	}
	offset, size, err := rootInTable(image, imageSize, sector, header)
	if err != nil {
		return nil, err
	}
	return io.NewSectionReader(image, offset, size), nil
}

// Only partition selection treats an invalid header as an error. Format
// detection continues looking because file data can contain the signature.
func gptHeader(image *io.SectionReader, reportInvalid bool) ([]byte, int64, error) {
	for _, sector := range sectorSizes {
		var signature [8]byte
		if image.Size() < sector+int64(len(signature)) {
			continue
		}
		if _, err := image.ReadAt(signature[:], sector); err != nil {
			return nil, 0, fmt.Errorf("read GPT signature: %w", err)
		}
		if string(signature[:]) == "EFI PART" {
			header := make([]byte, min(sector, image.Size()-sector))
			if _, err := image.ReadAt(header, sector); err != nil {
				return nil, 0, fmt.Errorf("read GPT header: %w", err)
			}
			if err := checkGPTHeader(header); err != nil {
				if reportInvalid {
					return nil, 0, err
				}
				continue
			}
			return header, sector, nil
		}
	}
	return nil, 0, nil
}

func checkGPTHeader(header []byte) error {
	if len(header) < 92 {
		return errors.New("truncated GPT header")
	}
	le := binary.LittleEndian
	headerSize := le.Uint32(header[12:16])
	if headerSize < 92 || int64(headerSize) > int64(len(header)) {
		return fmt.Errorf("invalid GPT header size %d", headerSize)
	}
	checked := bytes.Clone(header[:headerSize])
	clear(checked[16:20])
	if crc32.ChecksumIEEE(checked) != le.Uint32(header[16:20]) {
		return errors.New("GPT header checksum mismatch")
	}
	if myLBA := le.Uint64(header[24:32]); myLBA != 1 {
		return fmt.Errorf("GPT header records its own LBA as %d, want 1", myLBA)
	}
	return nil
}

func rootInTable(r io.ReaderAt, imageSize, sector int64, header []byte) (offset, size int64, err error) {
	// Each LBA and size is bounded by the image before it is scaled, so
	// crafted header fields cannot overflow an offset or an allocation.
	le := binary.LittleEndian
	imageSectors := uint64(imageSize / sector)
	entriesLBA := le.Uint64(header[72:80])
	if entriesLBA < 2 || entriesLBA >= imageSectors {
		return 0, 0, fmt.Errorf("invalid GPT partition array LBA %d", entriesLBA)
	}
	count := int64(le.Uint32(header[80:84]))
	entrySize := int64(le.Uint32(header[84:88]))
	if entrySize < 128 || entrySize > 4096 || entrySize%8 != 0 || count > (1<<20)/entrySize {
		return 0, 0, fmt.Errorf("invalid GPT partition array of %d entries of %d bytes", count, entrySize)
	}
	entries := make([]byte, count*entrySize)
	if _, err := r.ReadAt(entries, int64(entriesLBA)*sector); err != nil {
		return 0, 0, fmt.Errorf("read GPT partition array: %w", err)
	}
	if crc32.ChecksumIEEE(entries) != le.Uint32(header[88:92]) {
		return 0, 0, errors.New("GPT partition array checksum mismatch")
	}

	// Select by type so unrelated partitions and their order are immaterial.
	roots := 0
	for entry := range slices.Chunk(entries, int(entrySize)) {
		if [16]byte(entry[:16]) != rootX86_64 {
			continue
		}
		roots++
		first, last := le.Uint64(entry[32:40]), le.Uint64(entry[40:48])
		if first == 0 || last < first {
			return 0, 0, fmt.Errorf("invalid root partition extent %d-%d", first, last)
		}
		if last >= imageSectors {
			return 0, 0, fmt.Errorf("root partition extent %d-%d extends past the end of the %d-sector image", first, last, imageSectors)
		}
		offset, size = int64(first)*sector, int64(last-first+1)*sector
	}
	if roots != 1 {
		return 0, 0, fmt.Errorf("expected one x86-64 root partition, found %d", roots)
	}
	return offset, size, nil
}
