// Package hostpaths owns the protected /etc paths shared by native configuration
// and external confext inspection.
package hostpaths

import (
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
)

type Owner uint8

const (
	Unprotected Owner = iota
	KatlOS
	HostPolicy
	Kubeadm
	ReleaseRecord
)

// Protected reports the owner of a clean absolute /etc path. The matching
// prefix is set for protected directory trees.
func Protected(name string) (Owner, string) {
	switch name {
	case "/etc/fstab", "/etc/hostname":
		return KatlOS, ""
	case "/etc/group", "/etc/gshadow", "/etc/passwd", "/etc/shadow",
		"/etc/ssh/sshd_config", "/etc/subgid", "/etc/subuid", "/etc/sudoers":
		return HostPolicy, ""
	}
	for _, tree := range []struct {
		path  string
		owner Owner
	}{
		{"/" + extensionrecord.ConfextReleaseDirectory, ReleaseRecord},
		{"/etc/katl", KatlOS},
		{"/etc/kubernetes", Kubeadm},
		{"/etc/pam.d", HostPolicy},
		{"/etc/security", HostPolicy},
		{"/etc/ssh/authorized_keys", KatlOS},
		{"/etc/ssh/sshd_config.d", HostPolicy},
		{"/etc/sudoers.d", HostPolicy},
		{"/etc/sysusers.d", HostPolicy},
	} {
		if name == tree.path || strings.HasPrefix(name, tree.path+"/") {
			return tree.owner, tree.path
		}
	}
	return Unprotected, ""
}
