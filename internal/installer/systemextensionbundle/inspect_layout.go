package systemextensionbundle

import (
	"io/fs"
	"path"
	"strings"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

const (
	unitDirectory    = "/usr/lib/systemd/system"
	commandDirectory = "/usr/bin"
)

// inspectedClasses are the path classes whose content the inspector judges. The
// layout also classifies paths of other classes, which inspection refuses.
var inspectedClasses = []string{"core", "systemd.units", "containerd.runtime", "cni.plugin"}

type layoutRule struct {
	class  string
	root   string
	depth  int // 0 is one exact file, 1 is flat, -1 permits a tree.
	suffix string
	// named entries are flat, and each is a link to a program under the
	// private prefix.
	named bool
}

func within(name, root string) bool {
	return name == root || strings.HasPrefix(name, root+"/")
}

// prefix is the directory that holds the extension's private content.
func (i *inspector) prefix() string { return "/" + extensionrecord.Prefix(i.id) }

func (i *inspector) layout(class extensionrecord.Class) []layoutRule {
	var rules []layoutRule
	if class == extensionrecord.Confext {
		rules = []layoutRule{
			{class: "containerd.runtime", root: "/etc/containerd/conf.d/50-" + i.id + ".toml"},
			{class: "dbus.system", root: "/etc/dbus-1/system.d", depth: 1, suffix: ".conf"},
			{class: "udev.rules", root: "/etc/udev/rules.d", depth: 1, suffix: ".rules"},
			{class: "sysctl", root: "/etc/sysctl.d", depth: 1, suffix: ".conf"},
			{class: "modules-load", root: "/etc/modules-load.d", depth: 1, suffix: ".conf"},
			{class: "cdi", root: "/etc/cdi", depth: 1},
		}
		if i.privateID {
			rules = append(rules, layoutRule{class: "core", root: "/etc/" + i.id, depth: -1})
		}
		return rules
	}
	rules = []layoutRule{
		{class: "dbus.system", root: "/usr/share/dbus-1/system.d", depth: 1, suffix: ".conf"},
		{class: "dbus.system", root: "/usr/share/dbus-1/system-services", depth: 1, suffix: ".service"},
		{class: "udev.rules", root: "/usr/lib/udev/rules.d", depth: 1, suffix: ".rules"},
		{class: "firmware", root: "/usr/lib/firmware", depth: -1},
		{class: "sysctl", root: "/usr/lib/sysctl.d", depth: 1, suffix: ".conf"},
		{class: "modules-load", root: "/usr/lib/modules-load.d", depth: 1, suffix: ".conf"},
		{class: "cdi", root: "/usr/share/cdi", depth: 1},
		{class: "cni.plugin", root: "/usr/libexec/cni", depth: 1, named: true},
		{class: "systemd.units", root: unitDirectory, depth: 1},
		{class: "core", root: commandDirectory, depth: 1, named: true},
	}
	if i.privateID {
		rules = append(rules, layoutRule{class: "core", root: i.prefix(), depth: -1})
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
		if rule.named {
			// entryType judges where the link leads.
			if entry.Type == extensionimage.TypeSymlink && path.Dir(name) == rule.root {
				return rule.class
			}
			i.reject("named entry", name, "a command or plugin entry is a relative symbolic link. Install the program under %q and link this path to it", i.prefix())
			return ""
		}
		if entry.Type == extensionimage.TypeRegular &&
			(rule.depth == 0 && name == rule.root ||
				rule.depth == 1 && path.Dir(name) == rule.root && strings.HasSuffix(name, rule.suffix)) {
			return rule.class
		}
		// Once an integration subtree matches, no private rule may claim it.
		break
	}
	private := i.prefix()
	if class == extensionrecord.Confext {
		private = "/etc/" + i.id
	}
	i.reject("closed layout", name, "path or entry type is outside the allowed %s layout. Move private content under %q, or remove it", class, private)
	return ""
}

func (i *inspector) unitPath(entry extensionimage.Entry, entries map[string]extensionimage.Entry) string {
	name := entry.Path
	relative := strings.TrimPrefix(name, unitDirectory+"/")
	first, rest, nested := strings.Cut(relative, "/")
	unit, dropIn := strings.CutSuffix(first, ".d")
	owned := !dropIn || entries[unitDirectory+"/"+unit].Type == extensionimage.TypeRegular
	suffix := path.Ext(unit)
	stem := strings.TrimSuffix(unit, suffix)
	// systemd applies a drop-in directory such as "foo-.service.d" to every
	// unit whose name starts with "foo-", and "foo-@.service.d" to every such
	// template instance.
	prefix, _, _ := strings.Cut(stem, "@")
	if manifest.ValidSystemdUnitName(unit) && (strings.HasSuffix(stem, "-") || strings.HasSuffix(prefix, "-")) {
		i.reject("systemd.units layout", name, `a unit name that has "-" before "@" or its suffix takes drop-ins for every unit with that prefix. Rename the unit`)
		return ""
	}
	// A socket, timer, path or automount unit activates the unit of its own
	// name unless it says otherwise.
	var implied string
	switch suffix {
	case ".socket", ".timer", ".path":
		implied = stem + ".service"
	case ".automount":
		implied = stem + ".mount"
	}
	if !dropIn && !nested && manifest.ProtectedSystemdUnit(implied) {
		i.reject("systemd.units layout", name, "the unit activates %s by its name, which KatlOS protects. Rename the unit", implied)
		return ""
	}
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
		i.symlink(entry, entries, rules)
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

// ADR-020, Named entries. A link either stays within a private prefix or is a
// named entry that leads into the private prefix.
func (i *inspector) symlink(entry extensionimage.Entry, entries map[string]extensionimage.Entry, rules []layoutRule) {
	for _, rule := range rules {
		switch {
		case rule.named && path.Dir(entry.Path) == rule.root:
			if !i.namedEntry(entry, entries) {
				i.reject("named entry", entry.Path, "target %q does not lead to an executable file under %q. Use a relative link to a program there", entry.Link, i.prefix())
			}
			return
		case rule.class == "core" && rule.depth == -1 && entry.Path != rule.root && within(entry.Path, rule.root):
			if _, ok := resolvePrivateLink(entry.Path, rule.root, entries); !ok {
				i.reject("symlink", entry.Path, "target %q does not resolve within %q. Use a relative target that stays within this prefix", entry.Link, rule.root)
			}
			return
		}
	}
	i.reject("symlink", entry.Path, "symlinks must be inside a private prefix. Use a regular file")
}

// namedEntry reports whether a link outside the private prefix climbs towards
// the root, descends into the prefix, and there reaches an executable file.
func (i *inspector) namedEntry(entry extensionimage.Entry, entries map[string]extensionimage.Entry) bool {
	if path.IsAbs(entry.Link) {
		return false
	}
	prefix := i.prefix()
	current, pending := path.Dir(entry.Path), entry.Link
	for current != prefix {
		if pending == "" {
			return false
		}
		var part string
		part, pending, _ = strings.Cut(pending, "/")
		switch part {
		case "", ".":
		case "..":
			current = path.Dir(current)
		default:
			// Any other directory could be a link on the host.
			current = path.Join(current, part)
			if !within(prefix, current) {
				return false
			}
		}
	}
	// The entry is the first link of the lookup.
	target, ok := resolveWithin(prefix, pending, 1, entries)
	return ok && executable(entries[target])
}

func executable(entry extensionimage.Entry) bool {
	return entry.Type == extensionimage.TypeRegular && entry.Mode&0o111 != 0
}

func resolvePrivateLink(name, root string, entries map[string]extensionimage.Entry) (string, bool) {
	return resolveWithin(root, strings.TrimPrefix(name, root+"/"), 0, entries)
}

// resolveWithin follows pending from root without leaving it, after links
// already followed. It resolves one component at a time because cleaning
// "link/.." before following link could miss an escape. Kernel pathname lookup
// permits at most 40 links.
func resolveWithin(root, pending string, links int, entries map[string]extensionimage.Entry) (string, bool) {
	current := root
	for pending != "" {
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
