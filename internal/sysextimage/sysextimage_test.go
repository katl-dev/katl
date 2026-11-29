package sysextimage

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

type countReads struct{ reads int }

func (r *countReads) ReadAt([]byte, int64) (int, error) {
	r.reads++
	return 0, nil
}

func TestNegativeImageSize(t *testing.T) {
	r := new(countReads)
	if _, err := HasPartitionTable(r, -1); err == nil || !strings.Contains(err.Error(), "negative image size") {
		t.Errorf("HasPartitionTable() = %v, want a negative image size error", err)
	}
	if _, err := RootPartition(r, -1); err == nil || !strings.Contains(err.Error(), "negative image size") {
		t.Errorf("RootPartition() = %v, want a negative image size error", err)
	}
	if r.reads != 0 {
		t.Fatalf("negative size caused %d reads, want zero", r.reads)
	}
}

func TestCheckExtractor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		help    string
		wantErr string
	}{
		{name: "supports extract", help: " --extract[=X]          check if all files are well encoded, optionally extract to X"},
		{name: "predates extract", help: " -d#                    set output message level to # (maximum 9)", wantErr: "supports --extract"},
		{name: "absent", wantErr: "install erofs-utils"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.help != "" {
				// PATH holds only this script, so it uses shell builtins.
				script := "#!/bin/sh\nprintf '%s\\n' 'usage: [options] IMAGE' '" + tc.help + "'\n"
				if err := os.WriteFile(filepath.Join(bin, "fsck.erofs"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)

			err := CheckExtractor(t.Context())

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckExtractor() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckExtractor() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestHasPartitionTable(t *testing.T) {
	const size = 8 << 10
	for _, tc := range []struct {
		name string
		// block is the block size the Driver Descriptor Record declares, and
		// signature is written at that offset.
		block     uint16
		signature string
		want      bool
	}{
		{name: "256-byte blocks", block: 256, signature: "PM", want: true},
		{name: "2048-byte blocks", block: 2048, signature: "PM", want: true},
		{name: "old map signature", block: 256, signature: "TS", want: true},
		{name: "signature in the last bytes", block: size - 2, signature: "PM", want: true},
		{name: "descriptor without a map", block: 256},
		{name: "zero block size", block: 0},
		{name: "map past the image end", block: size - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := make([]byte, size)
			copy(image[tc.block:], tc.signature)
			copy(image, "ER") // Driver Descriptor Record.
			binary.BigEndian.PutUint16(image[2:4], tc.block)

			found, err := HasPartitionTable(bytes.NewReader(image), size)

			if err != nil || found != tc.want {
				t.Fatalf("HasPartitionTable() = %v, %v, want %v", found, err, tc.want)
			}
		})
	}
}

func TestRootPartitionWithoutGPT(t *testing.T) {
	const size = 16 << 10
	image := strings.NewReader(strings.Repeat("\x00", size))

	if _, err := RootPartition(image, size); err == nil || !strings.Contains(err.Error(), "no GPT partition table") {
		t.Fatalf("RootPartition() error = %v, want no GPT partition table", err)
	}
}

func TestRootPartition(t *testing.T) {
	le := binary.LittleEndian
	setArray := func(count, entrySize uint32) func([]byte) {
		return func(header []byte) {
			le.PutUint32(header[80:84], count)
			le.PutUint32(header[84:88], entrySize)
		}
	}
	for _, tc := range []struct {
		name    string
		sector  int64
		sectors int64
		parts   []workstationtest.GPTPartition
		// editHeader changes header fields before the header checksum is
		// computed; corrupt changes the finished image.
		editHeader func(header []byte)
		corrupt    func(image []byte)
		wantOffset int64
		wantSize   int64
		wantErr    string
	}{
		{
			name: "512-byte sectors", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			wantOffset: 2 << 20, wantSize: 2 << 20,
		},
		{
			name: "4096-byte sectors", sector: 4096, sectors: 2048,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 512, Last: 1023}},
			wantOffset: 2 << 20, wantSize: 2 << 20,
		},
		{
			name: "unrelated partition first", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTLinuxData, First: 2048, Last: 6143}, {Type: workstationtest.GPTRootX86_64, First: 6144, Last: 8191}},
			wantOffset: 3 << 20, wantSize: 1 << 20,
		},
		{
			name: "root ending at the last sector", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 8192, Last: 16383}},
			wantOffset: 4 << 20, wantSize: 4 << 20,
		},
		{
			name: "two roots", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 2048, Last: 4095}, {Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			wantErr: "expected one x86-64 root partition, found 2",
		},
		{
			name: "no root", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTLinuxData, First: 2048, Last: 4095}},
			wantErr: "expected one x86-64 root partition, found 0",
		},
		{
			name: "corrupt header checksum", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			corrupt: func(image []byte) { image[512+16] ^= 1 },
			wantErr: "GPT header checksum mismatch",
		},
		{
			name: "corrupt partition array", sector: 512, sectors: 16384,
			parts: []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			// The name of the first entry, which the array checksum covers.
			corrupt: func(image []byte) { image[2*512+56] ^= 1 },
			wantErr: "GPT partition array checksum mismatch",
		},
		{
			name: "first LBA zero", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 0, Last: 8191}},
			wantErr: "invalid root partition extent 0-8191",
		},
		{
			name: "last LBA before first", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 4095}},
			wantErr: "invalid root partition extent 4096-4095",
		},
		{
			name: "root past the image end", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 8192, Last: 16384}},
			wantErr: "extends past the end",
		},
		{
			name: "root LBA overflowing an offset", sector: 512, sectors: 16384,
			parts:   []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 1 << 62, Last: 1<<62 + 1}},
			wantErr: "extends past the end",
		},
		{
			name: "array size overflowing", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: setArray(0xffffffff, 0xfffffff8),
			wantErr:    "invalid GPT partition array of",
		},
		{
			name: "array over 1 MiB", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: setArray(8193, 128),
			wantErr:    "invalid GPT partition array of",
		},
		{
			name: "entry over 4096 bytes", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: setArray(1, 4104),
			wantErr:    "invalid GPT partition array of",
		},
		{
			name: "entry size not a multiple of 8", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: setArray(128, 132),
			wantErr:    "invalid GPT partition array of",
		},
		{
			name: "array overlapping the header", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: func(header []byte) { le.PutUint64(header[72:80], 1) },
			wantErr:    "invalid GPT partition array LBA 1",
		},
		{
			name: "array past the image end", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: func(header []byte) { le.PutUint64(header[72:80], 1<<62) },
			wantErr:    "invalid GPT partition array LBA",
		},
		{
			name: "header not at LBA 1", sector: 512, sectors: 16384,
			parts:      []workstationtest.GPTPartition{{Type: workstationtest.GPTRootX86_64, First: 4096, Last: 8191}},
			editHeader: func(header []byte) { le.PutUint64(header[24:32], 2) },
			wantErr:    "own LBA as 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := workstationtest.GPTImage(t, tc.sector, tc.sectors, tc.parts, tc.editHeader)
			if tc.corrupt != nil {
				tc.corrupt(image)
			}

			root, err := RootPartition(bytes.NewReader(image), int64(len(image)))

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RootPartition() = %v, %v, want an error containing %q", root, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, offset, size := root.Outer()
			if offset != tc.wantOffset || size != tc.wantSize {
				t.Fatalf("root section = %d, %d, want %d, %d", offset, size, tc.wantOffset, tc.wantSize)
			}
		})
	}
}
