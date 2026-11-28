package workstationtest

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"slices"
	"strings"
	"testing"
)

// Partition types used in sysext test fixtures.
const (
	GPTRootX86_64 = "4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709"
	GPTLinuxData  = "0FC63DAF-8483-4772-8E79-3D69D8477DE4"
)

// GPTPartition describes a fixture partition with inclusive sector bounds.
type GPTPartition struct {
	Type        string
	First, Last uint64
}

// GPTImage builds a disk fixture with protective MBR, primary and backup GPT
// headers, and partition arrays. editHeader can inject a checksummed fault
// into the primary header.
func GPTImage(t testing.TB, sector, sectors int64, parts []GPTPartition, editHeader func([]byte)) []byte {
	t.Helper()
	le := binary.LittleEndian
	const count, entrySize = 128, 128
	image := make([]byte, sector*sectors)

	mbr := image[:512]
	mbr[446+4] = 0xee // A partition of type EFI GPT protective.
	le.PutUint32(mbr[446+8:], 1)
	le.PutUint32(mbr[446+12:], uint32(min(sectors-1, 0xffffffff)))
	mbr[510], mbr[511] = 0x55, 0xaa

	entries := image[2*sector : 2*sector+count*entrySize]
	for i, part := range parts {
		entry := entries[i*entrySize : (i+1)*entrySize]
		copy(entry[0:16], guidBytes(t, part.Type))
		entry[16] = byte(i + 1) // A distinct unique partition GUID.
		le.PutUint64(entry[32:40], part.First)
		le.PutUint64(entry[40:48], part.Last)
	}

	backupLBA := sectors - 1
	backupArrayLBA := backupLBA - count*entrySize/sector
	copy(image[backupArrayLBA*sector:], entries)

	header := image[sector : sector+92]
	copy(header[0:8], "EFI PART")
	le.PutUint32(header[8:12], 0x00010000)
	le.PutUint32(header[12:16], 92)
	le.PutUint64(header[24:32], 1)
	le.PutUint64(header[32:40], uint64(backupLBA))
	le.PutUint64(header[40:48], uint64(2+count*entrySize/sector))
	le.PutUint64(header[48:56], uint64(sectors-2-count*entrySize/sector))
	header[56] = 1 // A non-zero disk GUID.
	le.PutUint64(header[72:80], 2)
	le.PutUint32(header[80:84], count)
	le.PutUint32(header[84:88], entrySize)
	le.PutUint32(header[88:92], crc32.ChecksumIEEE(entries))

	backup := image[backupLBA*sector : backupLBA*sector+92]
	copy(backup, header)
	le.PutUint64(backup[24:32], uint64(backupLBA))
	le.PutUint64(backup[32:40], 1)
	le.PutUint64(backup[72:80], uint64(backupArrayLBA))
	le.PutUint32(backup[16:20], crc32.ChecksumIEEE(backup))

	if editHeader != nil {
		editHeader(header)
	}
	le.PutUint32(header[16:20], crc32.ChecksumIEEE(header))
	return image
}

// guidBytes returns the on-disk form of a GUID, whose first three fields are
// little-endian.
func guidBytes(t testing.TB, guid string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(guid, "-", ""))
	if err != nil || len(b) != 16 {
		t.Fatalf("invalid GUID %q: %v", guid, err)
	}
	slices.Reverse(b[0:4])
	slices.Reverse(b[4:6])
	slices.Reverse(b[6:8])
	return b
}
