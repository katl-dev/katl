package systemextensionbundle

import (
	"maps"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const baseLabel = "the KatlOS base"

// measured inventories root-relative entries with their parent directories, as
// a measured image lists them. "name/" is a directory and "name->target" a
// symbolic link; anything else is a file.
func measured(entries ...string) pathinventory.Inventory {
	inventory := pathinventory.Inventory{}
	for _, spec := range entries {
		name, target, link := strings.Cut(spec, "->")
		entry := pathinventory.Entry{Type: pathinventory.File}
		switch {
		case link:
			entry = pathinventory.Entry{Type: pathinventory.Symlink, Target: target}
		case strings.HasSuffix(name, "/"):
			name = strings.TrimSuffix(name, "/")
			entry.Type = pathinventory.Directory
		}
		inventory[name] = entry
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			inventory[dir] = pathinventory.Entry{Type: pathinventory.Directory}
		}
	}
	return inventory
}

// bare lists files without any parent directory.
func bare(files ...string) pathinventory.Inventory {
	inventory := pathinventory.Inventory{}
	for _, name := range files {
		inventory[name] = pathinventory.Entry{Type: pathinventory.File}
	}
	return inventory
}

// with adds the second inventory's entries to the first.
func with(inventory, more pathinventory.Inventory) pathinventory.Inventory {
	maps.Copy(inventory, more)
	return inventory
}

func sysext(kind PathOwnerKind, name string, paths pathinventory.Inventory) PathOwner {
	return PathOwner{Label: name, Kind: kind, Class: extensionrecord.Sysext, Image: name + ".raw", Paths: paths}
}

func confextOwner(kind PathOwnerKind, name string, paths pathinventory.Inventory) PathOwner {
	return PathOwner{Label: name, Kind: kind, Class: extensionrecord.Confext, Image: name + ".raw", Paths: paths}
}

func operator(paths pathinventory.Inventory) PathOwner {
	return confextOwner(NodeConfigurationOwner, "operator", paths)
}

func shared(owner, other, name string) PathConflict {
	return PathConflict{Relation: PathShared, Owner: owner, Path: name, Other: other, OtherPath: name}
}

func overDirectory(owner, other, name string) PathConflict {
	return PathConflict{Relation: PathDirectory, Owner: owner, Path: name, Other: other, OtherPath: name}
}

func below(owner, name, other, above string) PathConflict {
	return PathConflict{Relation: PathAncestor, Owner: owner, Path: name, Other: other, OtherPath: above}
}

func wins(winner string, conflict PathConflict) PathConflict {
	conflict.Winner = winner
	return conflict
}

func rejections(err error) []error {
	if err == nil {
		return nil
	}
	return err.(interface{ Unwrap() []error }).Unwrap()
}

func TestCheckPaths(t *testing.T) {
	base := measured(
		"usr/bin/sh",
		"usr/bin/alias->sh",
		"usr/sbin->bin",
		"bin->usr/bin",
		"usr/lib/modules/6.1/drbd.ko",
		"usr/lib/modules/6.1/modules.dep",
		"etc/hosts",
	)
	tests := []struct {
		name          string
		base          pathinventory.Inventory
		owners        []PathOwner
		authorized    map[string]string
		legacyRefuses bool
		rejected      []error
		want          PathResult
	}{
		{
			name: "two bundles provide one file",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/bin/tool", "usr/bin/z")),
				sysext(BundleOwner, "b", measured("usr/bin/z", "usr/bin/tool")),
			},
			rejected: []error{shared("b", "a", "usr/bin/tool"), shared("b", "a", "usr/bin/z")},
		},
		{
			name: "file against a later directory",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/lib/x")),
				sysext(BundleOwner, "b", measured("usr/lib/x/y")),
			},
			rejected: []error{overDirectory("a", "b", "usr/lib/x")},
		},
		{
			name: "directory against a later file",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/lib/x/")),
				sysext(BundleOwner, "b", measured("usr/lib/x")),
			},
			rejected: []error{overDirectory("b", "a", "usr/lib/x")},
		},
		{
			name: "file above a path whose directory is not listed",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", bare("usr/lib/x/deep/y")),
				sysext(BundleOwner, "b", measured("usr/lib/x")),
			},
			rejected: []error{below("a", "usr/lib/x/deep/y", "b", "usr/lib/x")},
		},
		{
			name: "v3 bundle provides an instance of a base template",
			base: measured("usr/lib/systemd/system/getty@.service"),
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/lib/systemd/system/getty@tty1.service")),
			},
			rejected: []error{PathConflict{Relation: PathTemplate, Owner: "a", Path: "usr/lib/systemd/system/getty@tty1.service",
				Other: baseLabel, OtherPath: "usr/lib/systemd/system/getty@.service"}},
		},
		{
			name: "instance of a Katl layer's template and of a base template under etc",
			base: measured("etc/systemd/system/local@.timer"),
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/lib/systemd/system/katl@x.y.service", "usr/lib/systemd/system/local@x.timer")),
				sysext(KatlLayerOwner, "layer", measured("usr/lib/systemd/system/katl@.service")),
			},
			rejected: []error{
				PathConflict{Relation: PathTemplate, Owner: "a", Path: "usr/lib/systemd/system/katl@x.y.service",
					Other: "layer", OtherPath: "usr/lib/systemd/system/katl@.service"},
				PathConflict{Relation: PathTemplate, Owner: "a", Path: "usr/lib/systemd/system/local@x.timer",
					Other: baseLabel, OtherPath: "etc/systemd/system/local@.timer"},
			},
		},
		{
			name: "a claim admits only the instance it names",
			base: measured("usr/lib/systemd/system/getty@.service"),
			owners: []PathOwner{{Label: "a", Kind: BundleOwner, Class: extensionrecord.Sysext, Image: "a.raw",
				Paths:    measured("usr/lib/systemd/system/getty@tty1.service", "usr/lib/systemd/system/getty@tty2.service"),
				Replaces: []string{"getty@tty1.service"}}},
			rejected: []error{PathConflict{Relation: PathTemplate, Owner: "a", Path: "usr/lib/systemd/system/getty@tty2.service",
				Other: baseLabel, OtherPath: "usr/lib/systemd/system/getty@.service"}},
		},
		{
			name: "instances that override no base or Katl template",
			base: measured("usr/lib/systemd/system/getty@.service"),
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured(
					"usr/lib/systemd/system/own@.service", "usr/lib/systemd/system/own@x.service",
					"usr/lib/systemd/system/getty@tty1.socket")),
				sysext(LegacyBundleOwner, "old", measured("usr/lib/systemd/system/getty@tty1.service")),
			},
			legacyRefuses: true,
		},
		{
			name: "directories are shared",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/share/doc/a", "usr/bin/a")),
				sysext(BundleOwner, "b", measured("usr/share/doc/b", "usr/bin/b")),
			},
		},
		{
			name:     "bundle provides a base file",
			base:     base,
			owners:   []PathOwner{sysext(BundleOwner, "a", measured("usr/bin/sh"))},
			rejected: []error{shared("a", baseLabel, "usr/bin/sh")},
		},
		{
			name: "a copied base directory link resolves as the base's",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", with(bare("usr/sbin/t"), measured("usr/sbin->bin"))),
				sysext(BundleOwner, "b", measured("usr/bin/t")),
			},
			rejected: []error{PathConflict{Relation: PathShared, Owner: "b", Path: "usr/bin/t", Other: "a", OtherPath: "usr/sbin/t"}},
		},
		{
			name: "a directory in place of a base link keeps its own paths",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/sbin/t")),
				sysext(BundleOwner, "b", measured("usr/bin/t")),
			},
			rejected: []error{overDirectory(baseLabel, "a", "usr/sbin")},
		},
		{
			name:     "a link with another target is compared with the base's",
			base:     base,
			owners:   []PathOwner{sysext(BundleOwner, "a", measured("usr/sbin->lib"))},
			rejected: []error{shared("a", baseLabel, "usr/sbin")},
		},
		{
			name:     "a copied base file link is a second leaf",
			base:     base,
			owners:   []PathOwner{sysext(BundleOwner, "a", measured("usr/bin/alias->sh"))},
			rejected: []error{shared("a", baseLabel, "usr/bin/alias")},
		},
		{
			name: "chained absolute and relative base links",
			base: measured("usr/a->/usr/b", "usr/b->../usr/lib", "usr/lib/"),
			owners: []PathOwner{
				sysext(BundleOwner, "a", bare("usr/a/z")),
				sysext(BundleOwner, "b", measured("usr/lib/z")),
			},
			rejected: []error{PathConflict{Relation: PathShared, Owner: "b", Path: "usr/lib/z", Other: "a", OtherPath: "usr/a/z"}},
		},
		{
			name:   "a mounted prefix lies behind the base's prefix link",
			base:   measured("opt/katl->/run/katl/prefixes", "run/"),
			owners: []PathOwner{sysext(BundleOwner, "a", measured("opt/katl/a/bin/x"))},
		},
		{
			name:          "a merged image covers the prefix link",
			base:          measured("opt/katl->/run/katl/prefixes", "run/"),
			owners:        []PathOwner{sysext(LegacyBundleOwner, "a", measured("opt/katl/"))},
			legacyRefuses: true,
			rejected:      []error{overDirectory(baseLabel, "a", "opt/katl")},
		},
		{
			name:     "a looping base link ends",
			base:     measured("usr/l->l"),
			owners:   []PathOwner{sysext(BundleOwner, "a", bare("usr/l/z"))},
			rejected: []error{below("a", "usr/l/z", baseLabel, "usr/l")},
		},
		{
			name: "a dangling base link remains an ancestor",
			base: measured("etc/tool->missing/../present", "etc/present/"),
			owners: []PathOwner{
				operator(bare("etc/tool/config")),
				confextOwner(BundleOwner, "bundle", measured("etc/tool")),
			},
			rejected: []error{
				shared("bundle", baseLabel, "etc/tool"),
				below("operator", "etc/tool/config", "bundle", "etc/tool"),
			},
		},
		{
			name: "operator file conflicts with a sysext through a base directory link",
			base: measured("etc/tool->/usr/lib/tool", "usr/lib/tool/"),
			owners: []PathOwner{
				operator(bare("etc/tool/settings")),
				sysext(BundleOwner, "bundle", measured("usr/lib/tool/settings")),
			},
			rejected: []error{PathConflict{
				Relation: PathShared, Owner: "operator", Path: "etc/tool/settings",
				Other: "bundle", OtherPath: "usr/lib/tool/settings",
			}},
		},
		{
			name: "Katl layers are owners without layout rules",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/bin/kubelet")),
				sysext(KatlLayerOwner, "kubernetes", measured("usr/bin/kubelet", "usr/bin/sh", "usr/lib/modules/6.1/extra.ko")),
			},
			rejected: []error{shared("a", "kubernetes", "usr/bin/kubelet")},
		},
		{
			name: "Katl layers are not judged against each other",
			base: base,
			owners: []PathOwner{
				sysext(KatlLayerOwner, "first", measured("usr/bin/kubelet")),
				sysext(KatlLayerOwner, "second", measured("usr/bin/kubelet")),
			},
		},
		{
			name: "authorization covers one image against the base",
			base: base,
			owners: []PathOwner{
				sysext(BundleOwner, "drbd", measured("usr/lib/modules/6.1/drbd.ko", "usr/bin/sh")),
				sysext(BundleOwner, "other", measured("usr/lib/modules/6.1/drbd.ko")),
			},
			authorized: map[string]string{"usr/lib/modules/6.1/drbd.ko": "drbd.raw"},
			rejected: []error{
				shared("drbd", baseLabel, "usr/bin/sh"),
				shared("other", "drbd", "usr/lib/modules/6.1/drbd.ko"),
				shared("other", baseLabel, "usr/lib/modules/6.1/drbd.ko"),
			},
		},
		{
			name: "authorized index layer against another provider",
			base: base,
			owners: []PathOwner{
				sysext(KatlLayerOwner, "indexes", measured("usr/lib/modules/6.1/modules.dep")),
				sysext(BundleOwner, "a", measured("usr/lib/modules/6.1/modules.dep")),
			},
			authorized: map[string]string{"usr/lib/modules/6.1/modules.dep": "indexes.raw"},
			rejected: []error{
				shared("a", "indexes", "usr/lib/modules/6.1/modules.dep"),
				shared("a", baseLabel, "usr/lib/modules/6.1/modules.dep"),
			},
		},
		{
			name: "operator file replaces a bundled confext file",
			base: base,
			owners: []PathOwner{
				operator(measured("etc/tool/b.conf", "etc/tool/a.conf", "etc/hosts")),
				confextOwner(BundleOwner, "tool", measured("etc/tool/a.conf", "etc/tool/b.conf")),
				confextOwner(KatlLayerOwner, "generated", measured("etc/hosts")),
			},
			want: PathResult{Replaced: []PathReplacement{
				{Path: "etc/tool/a.conf", Owner: "tool", Image: "tool.raw"},
				{Path: "etc/tool/b.conf", Owner: "tool", Image: "tool.raw"},
			}},
		},
		{
			name: "operator file against a bundled directory",
			base: base,
			owners: []PathOwner{
				confextOwner(BundleOwner, "tool", measured("etc/tool/d/a.conf")),
				operator(measured("etc/tool/d")),
			},
			rejected: []error{overDirectory("operator", "tool", "etc/tool/d")},
		},
		{
			name: "operator file below a bundled file",
			base: base,
			owners: []PathOwner{
				confextOwner(BundleOwner, "tool", measured("etc/tool")),
				operator(bare("etc/tool/a.conf")),
			},
			legacyRefuses: false,
			rejected:      []error{below("operator", "etc/tool/a.conf", "tool", "etc/tool")},
		},
		{
			name: "operator file against a legacy directory without a legacy rule",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "tool", measured("etc/tool/d/a.conf")),
				operator(measured("etc/tool/d")),
			},
			want: PathResult{Warnings: []PathConflict{overDirectory("operator", "tool", "etc/tool/d")}},
		},
		{
			name: "legacy confexts warn with the winner in systemd's order",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "tool-10", measured("etc/tool.conf")),
				confextOwner(LegacyBundleOwner, "tool-9", measured("etc/tool.conf")),
			},
			legacyRefuses: true,
			want:          PathResult{Warnings: []PathConflict{wins("tool-10", shared("tool-9", "tool-10", "etc/tool.conf"))}},
		},
		{
			name: "every legacy confext collision names the top one",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "c", measured("etc/x")),
				confextOwner(LegacyBundleOwner, "a", measured("etc/x")),
				confextOwner(LegacyBundleOwner, "b", measured("etc/x")),
			},
			legacyRefuses: true,
			want: PathResult{Warnings: []PathConflict{
				wins("c", shared("a", "c", "etc/x")),
				wins("c", shared("b", "a", "etc/x")),
				wins("c", shared("b", "c", "etc/x")),
			}},
		},
		{
			name: "legacy confexts with equal version order have no known winner",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "tool-1", measured("etc/tool.conf")),
				confextOwner(LegacyBundleOwner, "tool-01", measured("etc/tool.conf")),
			},
			legacyRefuses: true,
			want: PathResult{Warnings: []PathConflict{{
				Relation: PathShared, Owner: "tool-01", Path: "etc/tool.conf",
				Other: "tool-1", OtherPath: "etc/tool.conf", OrderTied: true,
			}}},
		},
		{
			name: "operator file tops colliding legacy confexts",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "a", measured("etc/x")),
				confextOwner(LegacyBundleOwner, "b", measured("etc/x")),
				operator(measured("etc/x")),
			},
			legacyRefuses: true,
			want: PathResult{
				Warnings: []PathConflict{wins("operator", shared("b", "a", "etc/x"))},
				Replaced: []PathReplacement{
					{Path: "etc/x", Owner: "a", Image: "a.raw"},
					{Path: "etc/x", Owner: "b", Image: "b.raw"},
				},
			},
		},
		{
			name: "legacy confext file against a legacy directory",
			base: base,
			owners: []PathOwner{
				confextOwner(LegacyBundleOwner, "b", measured("etc/d")),
				confextOwner(LegacyBundleOwner, "a", measured("etc/d/x")),
			},
			legacyRefuses: true,
			want:          PathResult{Warnings: []PathConflict{wins("b", overDirectory("b", "a", "etc/d"))}},
		},
		{
			name: "legacy confext against a v3 confext under the legacy rule",
			base: base,
			owners: []PathOwner{
				confextOwner(BundleOwner, "new", measured("etc/x")),
				confextOwner(LegacyBundleOwner, "old", measured("etc/x")),
			},
			legacyRefuses: true,
			rejected:      []error{shared("old", "new", "etc/x")},
		},
		{
			name: "nil base skips only the base rules",
			owners: []PathOwner{
				sysext(BundleOwner, "a", measured("usr/bin/sh", "usr/bin/tool")),
				sysext(BundleOwner, "b", measured("usr/bin/tool")),
			},
			rejected: []error{shared("b", "a", "usr/bin/tool")},
		},
		{
			name: "entries that systemd does not merge are ignored",
			base: base,
			owners: []PathOwner{
				sysext(LegacyBundleOwner, "old", measured("etc/x", "etc/hosts", "bin/sh")),
				confextOwner(LegacyBundleOwner, "conf", measured("etc/x", "usr/bin/sh")),
				sysext(LegacyBundleOwner, "other", measured("etc/x")),
			},
			legacyRefuses: true,
		},
		{
			name: "uninventoried legacy image alone",
			base: base,
			owners: []PathOwner{
				{Label: "old", Kind: LegacyBundleOwner, Class: extensionrecord.Sysext, Image: "old.raw", Uninventoried: "unsupported layout"},
				sysext(LegacyBundleOwner, "older", measured("usr/bin/tool")),
			},
			legacyRefuses: true,
			want:          PathResult{Unchecked: []UncheckedImage{{Owner: "old", Image: "old.raw", Cause: "unsupported layout"}}},
		},
		{
			name: "uninventoried legacy image beside a v3 bundle",
			base: base,
			owners: []PathOwner{
				{Label: "old", Kind: LegacyBundleOwner, Class: extensionrecord.Sysext, Image: "old.raw", Uninventoried: "unsupported layout"},
				sysext(BundleOwner, "new", measured("usr/bin/tool")),
			},
			rejected: []error{UncheckedImage{Owner: "old", Image: "old.raw", Cause: "unsupported layout", Beside: "new"}},
		},
		{
			name: "empty legacy inventory beside a v3 bundle",
			base: base,
			owners: []PathOwner{
				sysext(LegacyBundleOwner, "old", pathinventory.Inventory{}),
				sysext(BundleOwner, "new", measured("usr/bin/tool")),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := CheckPaths(test.base, test.owners, test.authorized, test.legacyRefuses)

			if rejected := rejections(err); !reflect.DeepEqual(rejected, test.rejected) {
				t.Errorf("rejected = %#v, want %#v", rejected, test.rejected)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("result = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestCheckPathsLegacySeverity(t *testing.T) {
	base := measured("usr/bin/sh")
	tests := []struct {
		name  string
		other []PathOwner
		path  string
		with  string
	}{
		{name: "base", path: "usr/bin/sh", with: baseLabel},
		{name: "Katl layer", path: "usr/bin/kubelet", with: "kubernetes",
			other: []PathOwner{sysext(KatlLayerOwner, "kubernetes", measured("usr/bin/kubelet"))}},
		{name: "legacy sysext", path: "usr/bin/tool", with: "first",
			other: []PathOwner{sysext(LegacyBundleOwner, "first", measured("usr/bin/tool"))}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			owners := append(test.other, sysext(LegacyBundleOwner, "old", measured(test.path)))
			conflict := shared("old", test.with, test.path)

			got, err := CheckPaths(base, owners, nil, false)
			if err != nil || !reflect.DeepEqual(got, PathResult{Warnings: []PathConflict{conflict}}) {
				t.Errorf("without a legacy rule: result = %#v, error = %v", got, err)
			}

			got, err = CheckPaths(base, owners, nil, true)
			if !reflect.DeepEqual(rejections(err), []error{conflict}) || !reflect.DeepEqual(got, PathResult{}) {
				t.Errorf("under the legacy rule: result = %#v, error = %v", got, err)
			}
		})
	}

	t.Run("v3 bundles", func(t *testing.T) {
		owners := []PathOwner{
			sysext(BundleOwner, "a", measured("usr/bin/tool")),
			sysext(BundleOwner, "b", measured("usr/bin/tool")),
		}
		for _, refuses := range []bool{false, true} {
			_, err := CheckPaths(base, owners, nil, refuses)
			if !reflect.DeepEqual(rejections(err), []error{shared("b", "a", "usr/bin/tool")}) {
				t.Errorf("legacyRefuses %t: error = %v", refuses, err)
			}
		}
	})
}

func TestCheckPathsRefusesAnUnclassedOwner(t *testing.T) {
	owner := sysext(BundleOwner, "a", measured("usr/bin/sh"))
	owner.Class = ""

	if _, err := CheckPaths(measured("usr/bin/sh"), []PathOwner{owner}, nil, true); err == nil {
		t.Fatal("an owner without a class passed with none of its paths compared")
	}
}

func TestPathMessagesNameBothSides(t *testing.T) {
	tests := []struct {
		message error
		want    []string
	}{
		{shared("a", "b", "usr/x"), []string{`a path "/usr/x" conflicts with b`, "remove"}},
		{overDirectory("a", "b", "usr/x"), []string{`b provides "/usr/x" as a directory`}},
		{below("a", "usr/x/y", "b", "usr/x"), []string{`a path "/usr/x/y"`, `b provides "/usr/x" as a file`}},
		{PathConflict{Relation: PathShared, Owner: "a", Path: "usr/bin/t", Other: "b", OtherPath: "usr/sbin/t"}, []string{`"/usr/sbin/t"`}},
		{wins("b", shared("a", "b", "etc/x")), []string{"b takes effect"}},
		{UncheckedImage{Owner: "a", Image: "a.raw", Cause: "why"}, []string{`a image "a.raw"`, "(why)", "not checked"}},
		{UncheckedImage{Owner: "a", Image: "a.raw", Cause: "why", Beside: "b"}, []string{`a image "a.raw"`, "(why)", "together with b"}},
	}
	for _, test := range tests {
		for _, want := range test.want {
			if message := test.message.Error(); !strings.Contains(message, want) {
				t.Errorf("message %q lacks %q", message, want)
			}
		}
	}
}
