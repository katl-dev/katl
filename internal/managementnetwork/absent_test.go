package managementnetwork

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAbsentLinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc/systemd/network")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"10-lan.network":  "[Match]\nName=enp9s0\n",
		"20-data.network": "[Match]\nName=eno7 enp2s0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		present []string
		want    string
	}{
		{name: "misnamed", present: []string{"lo", "enp1s0", "enp2s0"}, want: "10-lan.network names interface enp9s0, which this node does not have"},
		{name: "alternative name", present: []string{"ens3", "enp9s0", "eno7"}},
		{name: "every unit absent", present: []string{"lo"}, want: "10-lan.network names interface enp9s0 and 20-data.network names interface eno7 or enp2s0, which this node does not have"},
		{name: "nothing observed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AbsentLinks(root, tc.present); got != tc.want {
				t.Fatalf("AbsentLinks(%v) = %q, want %q", tc.present, got, tc.want)
			}
		})
	}
}
