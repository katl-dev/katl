package networkdconfig

import (
	"reflect"
	"testing"
)

func TestRequiredNamedUnits(t *testing.T) {
	got := RequiredNamedUnits(map[string]string{
		"/etc/systemd/network/10-lan.network":               "[Match]\nName=enp9s0 eno9\n",
		"/etc/systemd/network/20-optional.network":          "[Match]\nName=wlan0\n[Link]\nRequiredForOnline=no\n",
		"/etc/systemd/network/30-glob.network":              "[Match]\nName=en*\n",
		"/etc/systemd/network/31-negated.network":           "[Match]\nName=!eth0\n",
		"/etc/systemd/network/32-mac.network":               "[Match]\nName=eth1\nMACAddress=02:00:00:00:00:01\n",
		"/etc/systemd/network/33-unmanaged.network":         "[Match]\nName=eth2\n[Link]\nUnmanaged=yes\n",
		"/etc/systemd/network/40-port.network":              "[Match]\nName=enp8s0\n[Network]\nBond=bond0\n",
		"/etc/systemd/network/50-dropin.network":            "[Match]\nName=enp7s0\n",
		"/etc/systemd/network/50-dropin.network.d/opt.conf": "[Link]\nRequiredForOnline=no\n",
		"/etc/systemd/network/60-reset.network":             "[Match]\nName=gone0\n",
		"/etc/systemd/network/60-reset.network.d/name.conf": "[Match]\nName=\nName=enp6s0\n",
		"/etc/systemd/network/70-dhcp.network":              DefaultContent,
	})

	want := []NamedUnit{
		{Unit: "10-lan.network", Names: []string{"enp9s0", "eno9"}},
		{Unit: "40-port.network", Names: []string{"enp8s0"}},
		{Unit: "60-reset.network", Names: []string{"enp6s0"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RequiredNamedUnits() = %#v, want %#v", got, want)
	}
}
