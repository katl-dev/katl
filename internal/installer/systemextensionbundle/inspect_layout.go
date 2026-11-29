package systemextensionbundle

import (
	"io/fs"
	"path"
	"strings"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

const unitDirectory = "/usr/lib/systemd/system"

type layoutRule struct {
	class  string
	root   string
	depth  int // 0 is one exact file, 1 is flat, -1 permits a tree.
	suffix string
}

func within(name, root string) bool {
	return name == root || strings.HasPrefix(name, root+"/")
}

func (i *inspector) layout(class extensionrecord.Class) []layoutRule {
	var rules []layoutRule
	if class == extensionrecord.Confext {
		rules = []layoutRule{
			{"containerd.runtime", "/etc/containerd/conf.d/50-" + i.id + ".toml", 0, ""},
			{"dbus.system", "/etc/dbus-1/system.d", 1, ".conf"},
			{"udev.rules", "/etc/udev/rules.d", 1, ".rules"},
			{"sysctl", "/etc/sysctl.d", 1, ".conf"},
			{"modules-load", "/etc/modules-load.d", 1, ".conf"},
			{"cdi", "/etc/cdi", 1, ""},
		}
		if i.privateID {
			rules = append(rules, layoutRule{"core", "/etc/" + i.id, -1, ""})
		}
		return rules
	}
	rules = []layoutRule{
		{"dbus.system", "/usr/share/dbus-1/system.d", 1, ".conf"},
		{"dbus.system", "/usr/share/dbus-1/system-services", 1, ".service"},
		{"udev.rules", "/usr/lib/udev/rules.d", 1, ".rules"},
		{"firmware", "/usr/lib/firmware", -1, ""},
		{"sysctl", "/usr/lib/sysctl.d", 1, ".conf"},
		{"modules-load", "/usr/lib/modules-load.d", 1, ".conf"},
		{"cdi", "/usr/share/cdi", 1, ""},
		{"cni.plugin", "/usr/libexec/cni", 1, ""},
		{"systemd.units", unitDirectory, 1, ""},
		{"core", "/usr/bin", 1, ""},
	}
	if i.privateID {
		rules = append(rules,
			layoutRule{"core", "/usr/lib/" + i.id, -1, ""},
			layoutRule{"core", "/usr/share/" + i.id, -1, ""},
			layoutRule{"core", "/usr/share/licenses/" + i.id, -1, ""},
			layoutRule{"core", "/opt/" + i.id, -1, ""},
		)
	}
	return rules
}

// ADR-020, Layout. Apply the image boundary and protected paths first,
// then the integration classes, then private paths and structural parents.
func (i *inspector) pathClass(entry extensionimage.Entry, class extensionrecord.Class, record string, entries map[string]extensionimage.Entry, rules []layoutRule) string {
	name := entry.Path
	dir := entry.Type == extensionimage.TypeDirectory
	if name == "/" {
		return ""
	}
	if name == record {
		if entry.Type != extensionimage.TypeRegular {
			i.reject("release record", name, "the release record must be a regular file. Replace it with a manifest-matching file")
		}
		return "core"
	}
	merged, _ := extensionrecord.ClassOf(strings.TrimPrefix(name, "/"))
	if class == extensionrecord.Confext && merged == class {
		// The release record's directory is a structural parent of its own
		// record. Never exempt any other leaf below that directory.
		if err := manifest.CheckProtectedEtcPath(name); err != nil &&
			!(dir && name == path.Dir(record) && entries[record].Type == extensionimage.TypeRegular) {
			i.reject("protected /etc path", name, "%v. Remove it from the confext", err)
			return ""
		}
	} else if class == extensionrecord.Sysext && merged == class {
		for _, denied := range []string{"/usr/lib/modules", "/usr/lib/katl", "/usr/lib/os-release", "/usr/lib/sysusers.d", "/usr/lib/tmpfiles.d"} {
			if within(name, denied) {
				i.reject("protected sysext path", name, "KatlOS owns %q. Remove it from the sysext", denied)
				return ""
			}
		}
		if within(name, unitDirectory) && name != unitDirectory {
			return i.unitPath(entry, entries)
		}
	} else {
		i.reject("image class", name, "path is outside the %s image's allowed roots. Move it to the proper image or remove it", class)
		return ""
	}

	if name == path.Dir(record) && dir {
		return ""
	}
	for _, rule := range rules {
		if dir && (name != rule.root && within(rule.root, name) || name == rule.root && rule.depth == 1) {
			return ""
		}
		if !within(name, rule.root) {
			continue
		}
		if rule.depth == -1 && (name != rule.root || dir) {
			return rule.class
		}
		if entry.Type == extensionimage.TypeRegular &&
			(rule.depth == 0 && name == rule.root ||
				rule.depth == 1 && path.Dir(name) == rule.root && strings.HasSuffix(name, rule.suffix)) {
			return rule.class
		}
		// Once an integration subtree matches, no private rule may claim it.
		break
	}
	i.reject("closed layout", name, "path or entry type is outside the allowed %s layout. Move it to a supported path class or remove it", class)
	return ""
}

func (i *inspector) unitPath(entry extensionimage.Entry, entries map[string]extensionimage.Entry) string {
	name := entry.Path
	relative := strings.TrimPrefix(name, unitDirectory+"/")
	first, rest, nested := strings.Cut(relative, "/")
	unit, dropIn := strings.CutSuffix(first, ".d")
	owned := !dropIn || entries[unitDirectory+"/"+unit].Type == extensionimage.TypeRegular
	if manifest.ValidSystemdUnitName(unit) && !manifest.ProtectedSystemdUnit(unit) && owned {
		switch {
		case dropIn && !nested && entry.Type == extensionimage.TypeDirectory:
			return "systemd.units"
		case dropIn && nested && !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".conf") && entry.Type == extensionimage.TypeRegular:
			return "systemd.units"
		case !dropIn && !nested && entry.Type == extensionimage.TypeRegular:
			return "systemd.units"
		}
	}
	i.reject("systemd.units layout", name, "expected an unprotected unit or a drop-in for a unit in this image. Rename the unit or remove the entry")
	return ""
}

func (i *inspector) entryType(entry extensionimage.Entry, entries map[string]extensionimage.Entry, rules []layoutRule) {
	if entry.Mode&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		i.reject("entry mode", entry.Path, "setuid and setgid are forbidden. Remove the special mode bits")
	}
	for _, name := range entry.Xattrs {
		if strings.HasPrefix(name, "trusted.overlay.") || strings.HasPrefix(name, "user.overlay.") {
			i.reject("overlay attribute", entry.Path, "%q is forbidden. Remove it", name)
		}
	}
	switch entry.Type {
	case extensionimage.TypeRegular, extensionimage.TypeDirectory:
	case extensionimage.TypeSymlink:
		root := ""
		for _, rule := range rules {
			if rule.class == "core" && rule.depth == -1 && entry.Path != rule.root && within(entry.Path, rule.root) {
				root = rule.root
				break
			}
		}
		if root == "" {
			i.reject("symlink", entry.Path, "symlinks must be inside a private prefix. Use a regular file")
		} else if _, ok := resolvePrivateLink(entry.Path, root, entries); !ok {
			i.reject("symlink", entry.Path, "target %q does not resolve within %q. Use a relative target that stays within this prefix", entry.Link, root)
		}
	case extensionimage.TypeCharDevice:
		if entry.Rdev == 0 {
			i.reject("whiteout", entry.Path, "overlay whiteouts are forbidden. Remove the device node")
		} else {
			i.reject("entry type", entry.Path, "character devices are forbidden. Remove the device node")
		}
	default:
		i.reject("entry type", entry.Path, "%s is forbidden. Remove the entry", entry.Type)
	}
}

// Resolve one component at a time because cleaning "link/.." before following
// link could miss an escape. Kernel pathname lookup permits at most 40 links.
func resolvePrivateLink(name, root string, entries map[string]extensionimage.Entry) (string, bool) {
	current := root
	pending := strings.TrimPrefix(name, root+"/")
	for links := 0; pending != ""; {
		part, rest, more := strings.Cut(pending, "/")
		pending = rest
		switch part {
		case "", ".":
			continue
		case "..":
			if current == root {
				return "", false
			}
			current = path.Dir(current)
			continue
		}
		next := current + "/" + part
		entry, exists := entries[next]
		if exists && entry.Type == extensionimage.TypeSymlink {
			links++
			if links > maxPathLinks || path.IsAbs(entry.Link) {
				return "", false
			}
			pending = entry.Link
			if more {
				pending += "/" + rest
			}
			continue
		}
		if !exists || more && entry.Type != extensionimage.TypeDirectory {
			return "", false
		}
		current = next
	}
	return current, true
}
