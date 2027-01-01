package main

import "testing"

func TestConfigBundleCapacity(t *testing.T) {
	// 256 MiB is kept free, and the rest must hold three copies.
	for _, test := range []struct {
		availableKiB string
		want         uint64
	}{
		{availableKiB: "1048576", want: 256 << 20},
		{availableKiB: "131072", want: 0},
	} {
		got, err := configBundleCapacity(writeMemInfo(t, "MemAvailable: "+test.availableKiB+" kB\n"), t.TempDir())
		if err != nil {
			t.Fatalf("configBundleCapacity() error = %v", err)
		}
		if got != test.want {
			t.Errorf("capacity with %s KiB available = %d, want %d", test.availableKiB, got, test.want)
		}
	}
}
