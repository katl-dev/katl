package linkrecovery

import "testing"

// Each outcome starts with what happened and any next step. Joined summaries
// keep every sentence capitalised.
func TestRecordString(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record Record
		want   string
	}{
		{
			name:   "reconfigured",
			record: Record{Link: "enp1s0", Outcome: Reconfigured},
			want:   "Required link enp1s0 was reconfigured once in this boot after systemd-networkd reported no carrier while sysfs reported carrier up. No action is needed while the node is healthy",
		},
		{
			name:   "failed",
			record: Record{Link: "enp1s0", Outcome: Failed, Error: "networkctl reconfigure: exit status 1: access denied"},
			want:   "Required link enp1s0 could not be reconfigured. Inspect 'journalctl -b -u katl-link-recovery' on the node. If the link stays offline, run 'systemctl reboot' from a root shell on the node. Link enp1s0 recovery was triggered after systemd-networkd reported no carrier while sysfs reported carrier up. Reconfiguration error: networkctl reconfigure: exit status 1: access denied. 'katlctl node reboot <node>' works only while another management link reaches the node",
		},
		{
			name:   "attempted",
			record: Record{Link: "enp1s0", Outcome: Attempted},
			want:   "Required link enp1s0 reconfiguration result was not recorded. Inspect 'journalctl -b -u katl-link-recovery' on the node. If the link stays offline, run 'systemctl reboot' from a root shell on the node. Link enp1s0 recovery was attempted once in this boot after systemd-networkd reported no carrier while sysfs reported carrier up. 'katlctl node reboot <node>' works only while another management link reaches the node",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.record.String(); got != tc.want {
				t.Fatalf("String() =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}

	summary := Summary([]Record{{Link: "enp1s0", Outcome: Reconfigured}, {Link: "enp2s0", Outcome: Attempted}})
	want := "Required link enp1s0 was reconfigured once in this boot after systemd-networkd reported no carrier while sysfs reported carrier up. No action is needed while the node is healthy. " +
		"Required link enp2s0 reconfiguration result was not recorded. Inspect 'journalctl -b -u katl-link-recovery' on the node. If the link stays offline, run 'systemctl reboot' from a root shell on the node. Link enp2s0 recovery was attempted once in this boot after systemd-networkd reported no carrier while sysfs reported carrier up. 'katlctl node reboot <node>' works only while another management link reaches the node"
	if summary != want {
		t.Fatalf("Summary() =\n%s\nwant\n%s", summary, want)
	}
}
