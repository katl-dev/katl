package systemextensionbundle

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/systemdunit"
)

// maxPathLinks is the kernel's limit on symbolic links followed in one lookup.
const maxPathLinks = 40

// PathOwnerKind is the layer a set of paths belongs to, which decides what the
// paths are compared with and how severe a conflict is.
type PathOwnerKind int

const (
	// BundleOwner is an image of a v3 bundle.
	BundleOwner PathOwnerKind = iota
	// LegacyBundleOwner is an image of any selection whose record kind is not
	// v3, kernel selections included.
	LegacyBundleOwner
	// KatlLayerOwner is an image that KatlOS provides.
	KatlLayerOwner
	// NodeConfigurationOwner holds the files whose paths the operator names.
	NodeConfigurationOwner

	baseOwner
)

// PathOwner is one image, or the operator's files, and what it provides over
// the target's base.
type PathOwner struct {
	Label string // how a result names the owner
	Kind  PathOwnerKind
	// Class selects the hierarchies that systemd merges from the owner. Entries
	// outside them never reach the merged tree and are not compared.
	Class extensionrecord.Class
	Image string // activation file name
	Paths pathinventory.Inventory
	// Uninventoried says why the image has no inventory. It is empty when Paths
	// is the image's inventory, which may itself be empty.
	Uninventoried string
	// Replaces names the base units that the owner's extension claims to
	// replace. Decide refuses a claim that the target does not permit.
	Replaces []string
}

// PathRelation is how the two sides of a PathConflict collide.
type PathRelation string

const (
	// PathShared: both provide the same leaf.
	PathShared PathRelation = "shared"
	// PathAncestor: Other provides a non-directory above Owner's path.
	PathAncestor PathRelation = "ancestor"
	// PathDirectory: Other provides a directory where Owner provides a
	// non-directory.
	PathDirectory PathRelation = "directory"
	// PathTemplate: Owner provides an instance of the template unit that Other
	// provides, which systemd loads instead of the template.
	PathTemplate PathRelation = "template"
)

// PathConflict is a collision between two owners. Path and OtherPath are
// relative to the root, each as its owner's inventory spells it.
type PathConflict struct {
	Relation  PathRelation
	Path      string
	Owner     string
	OtherPath string
	Other     string
	// Winner names the owner whose entry takes effect. It is set only for a
	// collision between two legacy bundled confexts, which never rejects.
	Winner string
	// OrderTied means multiple legacy confexts share the highest precedence.
	OrderTied bool
}

func (c PathConflict) Error() string {
	reason := "both provide it"
	switch {
	case c.Relation == PathAncestor:
		reason = fmt.Sprintf("%s provides %q as a file, above this path", c.Other, "/"+c.OtherPath)
	case c.Relation == PathDirectory:
		reason = fmt.Sprintf("%s provides %q as a directory where %s provides a file", c.Other, "/"+c.OtherPath, c.Owner)
	case c.Relation == PathTemplate:
		reason = fmt.Sprintf("%s provides the template %q, which this instance overrides", c.Other, "/"+c.OtherPath)
	case c.OtherPath != c.Path:
		reason = fmt.Sprintf("%s provides the same file as %q", c.Other, "/"+c.OtherPath)
	}
	outcome := "remove the selection or republish the bundle without the path"
	if c.Winner != "" {
		outcome = c.Winner + " takes effect"
	} else if c.OrderTied {
		outcome = "systemd's image order does not determine which entry takes effect"
	}
	return fmt.Sprintf("%s path %q conflicts with %s: %s; %s", c.Owner, "/"+c.Path, c.Other, reason, outcome)
}

// UncheckedImage is an image without an inventory, whose paths were therefore
// not compared.
type UncheckedImage struct {
	Owner string
	Image string
	Cause string
	// Beside names the v3 bundle whose selection makes this a rejection. It is
	// empty in a warning.
	Beside string
}

func (u UncheckedImage) Error() string {
	message := fmt.Sprintf("%s image %q cannot be inventoried (%s)", u.Owner, u.Image, u.Cause)
	if u.Beside == "" {
		return message + ", so its paths were not checked"
	}
	return fmt.Sprintf("%s, so it cannot be selected together with %s; remove one of them or republish the image in a v3 bundle", message, u.Beside)
}

// PathReplacement is a bundled confext file that an operator file replaces.
// Path, Owner and Image identify the replaced file.
type PathReplacement struct {
	Path  string
	Owner string
	Image string
}

// PathResult is what CheckPaths found that does not reject the selection.
type PathResult struct {
	Warnings  []PathConflict
	Unchecked []UncheckedImage
	Replaced  []PathReplacement
}

// CheckPaths evaluates ADR-020, Path conflicts, between the target's base and
// the owners of a candidate selection. Paths are compared after their ancestors
// are resolved through the base's symbolic links. A v3 image's instance of a
// template unit of the base or a Katl layer collides with that template unless
// the image's extension claims to replace the instance.
//
// Only collisions with a bundle on at least one side are judged. authorized maps
// a path to the one image that may provide it over the base, as
// kernelmodule.AuthorizedPaths returns it. legacyRefuses is the target's legacy
// rule: without it a conflict with a legacy bundle on either side is a warning.
//
// A nil base skips the base rules and the link resolution, so two owners that
// reach one file through different base links are not compared.
//
// The error joins every rejecting PathConflict and UncheckedImage. The result is
// complete whether or not the error is nil.
func CheckPaths(base pathinventory.Inventory, owners []PathOwner, authorized map[string]string, legacyRefuses bool) (PathResult, error) {
	check := pathCheck{authorized: authorized, legacyRefuses: legacyRefuses}
	check.layers = []*pathLayer{{PathOwner: PathOwner{Label: "the KatlOS base", Kind: baseOwner, Paths: base}}}
	paths := map[string]bool{}
	var uninventoried []PathOwner
	v3 := ""
	for _, owner := range owners {
		if owner.Class != extensionrecord.Sysext && owner.Class != extensionrecord.Confext {
			return PathResult{}, fmt.Errorf("check paths: %s image %q has unknown class %q", owner.Label, owner.Image, owner.Class)
		}
		if owner.Kind == BundleOwner && v3 == "" {
			v3 = owner.Label
		}
		if owner.Uninventoried != "" {
			uninventoried = append(uninventoried, owner)
			continue
		}
		layer := &pathLayer{PathOwner: owner, names: mergedNames(base, owner)}
		if layer.legacyConfext() {
			name, err := extensionrecord.ImageName(owner.Image)
			if err != nil {
				return PathResult{}, fmt.Errorf("check paths: %s: %w", owner.Label, err)
			}
			layer.order = name
		}
		check.layers = append(check.layers, layer)
		for merged := range layer.names {
			paths[merged] = true
		}
	}

	for _, merged := range slices.Sorted(maps.Keys(paths)) {
		check.at(merged)
	}

	slices.SortFunc(check.refused, comparePathConflicts)
	slices.SortFunc(check.result.Warnings, comparePathConflicts)
	slices.SortFunc(check.result.Replaced, func(a, b PathReplacement) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Owner, b.Owner), strings.Compare(a.Image, b.Image))
	})
	var refusals []error
	for _, conflict := range check.refused {
		refusals = append(refusals, conflict)
	}

	slices.SortFunc(uninventoried, func(a, b PathOwner) int {
		return cmp.Or(strings.Compare(a.Label, b.Label), strings.Compare(a.Image, b.Image))
	})
	for _, owner := range uninventoried {
		unchecked := UncheckedImage{Owner: owner.Label, Image: owner.Image, Cause: owner.Uninventoried, Beside: v3}
		if v3 == "" {
			check.result.Unchecked = append(check.result.Unchecked, unchecked)
		} else {
			refusals = append(refusals, unchecked)
		}
	}
	return check.result, errors.Join(refusals...)
}

type pathLayer struct {
	PathOwner
	// names maps each merged path to the owner's spelling of it. The base spells
	// every path as merged and has none.
	names map[string]string
	order string // image name that orders a legacy confext
}

func (l *pathLayer) provides(merged string) (string, pathinventory.Entry, bool) {
	name, ok := merged, true
	if l.Kind != baseOwner {
		name, ok = l.names[merged]
	}
	entry, found := l.Paths[name]
	return name, entry, ok && found
}

func (l *pathLayer) legacyConfext() bool {
	return l.Kind == LegacyBundleOwner && l.Class == extensionrecord.Confext
}

// rank orders the base, Katl's layers, the extensions and the operator by
// precedence.
func (l *pathLayer) rank() int {
	switch l.Kind {
	case baseOwner:
		return 0
	case KatlLayerOwner:
		return 1
	case NodeConfigurationOwner:
		return 3
	default:
		return 2
	}
}

// compared reports whether either side is a bundle. The base, Katl's images and
// the operator's files are not a selection's, so a collision among them says
// nothing about it. A published Kubernetes payload and the endpoint advertiser
// hold the same units.
func compared(a, b PathOwnerKind) bool {
	bundle := func(kind PathOwnerKind) bool { return kind == BundleOwner || kind == LegacyBundleOwner }
	return bundle(a) || bundle(b)
}

// mergedNames selects the entries of an image that reach the merged tree and
// keys them by their path there.
func mergedNames(base pathinventory.Inventory, owner PathOwner) map[string]string {
	names := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(owner.Paths)) {
		if class, ok := extensionrecord.ClassOf(name); !ok || class != owner.Class {
			continue
		}
		entry := owner.Paths[name]
		merged := mergedPath(base, owner.Paths, name)
		// A copy of one of the base's directory links resolves as that link does.
		if entry.Type == pathinventory.Symlink && base[merged] == entry &&
			mergedPath(base, nil, merged+"/.") != merged {
			continue
		}
		if previous, ok := names[merged]; !ok || owner.Paths[previous].Type == pathinventory.Directory {
			names[merged] = name
		}
	}
	return names
}

// mergedPath resolves the ancestors of name through the base's symbolic links,
// except where own, the inventory that provides name, replaces a link with
// something else. Resolution stays within the root.
func mergedPath(base, own pathinventory.Inventory, name string) string {
	links := 0
	resolved, _ := resolveAncestors(base, own, "", name, &links, false)
	return resolved
}

// A link target must be traversable, even if a later ".." would remove a
// component that is missing or is not a directory.
func resolveAncestors(base, own pathinventory.Inventory, resolved, name string, links *int, requiresDirectory bool) (string, bool) {
	for {
		part, rest, more := strings.Cut(name, "/")
		next := path.Join("/", resolved, part)[1:]
		if !more {
			return next, true
		}
		name = rest
		if link, ok := base[next]; ok && link.Type == pathinventory.Symlink && *links < maxPathLinks {
			if entry, replaced := own[next]; !replaced || entry == link {
				(*links)++
				parent := resolved
				if path.IsAbs(link.Target) {
					parent = ""
				}
				target, traversable := resolveAncestors(base, own, parent, strings.TrimPrefix(link.Target, "/")+"/.", links, true)
				if traversable {
					resolved = target
					continue
				}
			}
		}
		if requiresDirectory && part != "" && part != "." && part != ".." && base[next].Type != pathinventory.Directory {
			return "", false
		}
		resolved = next
	}
}

type pathCheck struct {
	layers        []*pathLayer
	authorized    map[string]string
	legacyRefuses bool
	refused       []PathConflict
	result        PathResult
}

type pathSide struct {
	layer  *pathLayer
	merged string
}

// at reports the collisions of every owner's entry at one merged path, with the
// entries at the same path and with the non-directories above it.
func (c *pathCheck) at(merged string) {
	c.instance(merged)

	for i, first := range c.layers {
		_, firstEntry, ok := first.provides(merged)
		if !ok {
			continue
		}
		for _, second := range c.layers[i+1:] {
			_, secondEntry, ok := second.provides(merged)
			if !ok || !compared(first.Kind, second.Kind) {
				continue
			}
			firstDir := firstEntry.Type == pathinventory.Directory
			secondDir := secondEntry.Type == pathinventory.Directory
			a, b := pathSide{first, merged}, pathSide{second, merged}
			switch {
			case firstDir && secondDir:
			case firstDir:
				c.report(PathDirectory, b, a)
			case secondDir:
				c.report(PathDirectory, a, b)
			case first.rank() > second.rank():
				c.report(PathShared, a, b)
			default:
				c.report(PathShared, b, a)
			}
		}
	}

	for _, below := range c.layers[1:] {
		if _, _, ok := below.provides(merged); !ok {
			continue
		}
		for above := path.Dir(merged); above != "."; above = path.Dir(above) {
			// An owner's own entry above its path is compared at that path.
			if _, _, ok := below.provides(above); ok {
				continue
			}
			for _, other := range c.layers {
				_, entry, ok := other.provides(above)
				if ok && other != below && entry.Type != pathinventory.Directory && compared(below.Kind, other.Kind) {
					c.report(PathAncestor, pathSide{below, merged}, pathSide{other, above})
				}
			}
		}
	}
}

// instance refuses a v3 image's instance of a template unit that the base or a
// Katl layer provides. No path is shared, but systemd loads the instance's file
// instead of the template.
func (c *pathCheck) instance(merged string) {
	directory, unit := path.Split(merged)
	units := strings.TrimPrefix(unitDirectory, "/")
	prefix, instance, found := strings.Cut(unit, "@")
	suffix := path.Ext(instance)
	if path.Clean(directory) != units || !found || instance == suffix {
		return
	}
	template := prefix + "@" + suffix

	for _, image := range c.layers[1:] {
		name, _, ok := image.provides(merged)
		if !ok || image.Kind != BundleOwner || slices.Contains(image.Replaces, unit) {
			continue
		}
		for _, lower := range c.layers {
			// A unit of this name there is compared as the shared path.
			if _, _, ok := lower.provides(merged); ok || lower.rank() >= image.rank() {
				continue
			}
			for _, dir := range []string{units, "etc/systemd/system"} {
				if other, _, ok := lower.provides(dir + "/" + template); ok {
					c.refused = append(c.refused, PathConflict{
						Relation: PathTemplate,
						Path:     name, Owner: image.Label,
						OtherPath: other, Other: lower.Label,
					})
				}
			}
		}
	}
}

func (c *pathCheck) report(relation PathRelation, owner, other pathSide) {
	if behindPrefixLink(owner, other) || behindPrefixLink(other, owner) {
		return
	}
	ownerName, _, _ := owner.layer.provides(owner.merged)
	otherName, _, _ := other.layer.provides(other.merged)
	conflict := PathConflict{
		Relation: relation,
		Path:     ownerName, Owner: owner.layer.Label,
		OtherPath: otherName, Other: other.layer.Label,
	}

	if relation != PathAncestor {
		base, image := owner.layer, other.layer
		if image.Kind == baseOwner {
			base, image = image, base
		}
		if allowed, ok := c.authorized[owner.merged]; ok && base.Kind == baseOwner && allowed == image.Image {
			return
		}
	}
	// The operator's file is the higher side of a shared leaf.
	if relation == PathShared && owner.layer.Kind == NodeConfigurationOwner && other.layer.Class == extensionrecord.Confext {
		c.result.Replaced = append(c.result.Replaced, PathReplacement{Path: otherName, Owner: other.layer.Label, Image: other.layer.Image})
		return
	}

	switch {
	case owner.layer.legacyConfext() && other.layer.legacyConfext():
		conflict.Winner, conflict.OrderTied = c.winner(owner, other)
		c.result.Warnings = append(c.result.Warnings, conflict)
	case !c.legacyRefuses && (owner.layer.Kind == LegacyBundleOwner || other.layer.Kind == LegacyBundleOwner):
		c.result.Warnings = append(c.result.Warnings, conflict)
	default:
		c.refused = append(c.refused, conflict)
	}
}

// behindPrefixLink reports whether base is the base's entry at the prefix root
// and image is a v3 image. Such an image is mounted, so its private prefix lies
// behind the base's link there and nothing of it merges over the link.
func behindPrefixLink(base, image pathSide) bool {
	return base.layer.Kind == baseOwner && base.merged == extensionrecord.PrefixRoot && image.layer.Kind == BundleOwner
}

// winner names the owner that takes effect where two legacy confexts collide:
// the last in systemd's order of every legacy confext at the path, or the
// operator's file above them all.
func (c *pathCheck) winner(owner, other pathSide) (string, bool) {
	top := owner.layer
	candidates := []*pathLayer{other.layer}
	if owner.merged == other.merged {
		for _, layer := range c.layers[1:] {
			_, entry, ok := layer.provides(owner.merged)
			if ok && (layer.legacyConfext() || layer.Kind == NodeConfigurationOwner && entry.Type != pathinventory.Directory) {
				candidates = append(candidates, layer)
			}
		}
	}
	tied := false
	for _, layer := range candidates {
		order := cmp.Or(
			cmp.Compare(layer.rank(), top.rank()),
			systemdunit.CompareVersions(layer.order, top.order),
		)
		if order > 0 {
			top = layer
			tied = false
		} else if order == 0 && layer != top && layer.order != top.order {
			tied = true
		}
	}
	if tied {
		return "", true
	}
	return top.Label, false
}

func comparePathConflicts(a, b PathConflict) int {
	return cmp.Or(
		strings.Compare(a.Path, b.Path),
		strings.Compare(a.OtherPath, b.OtherPath),
		strings.Compare(a.Owner, b.Owner),
		strings.Compare(a.Other, b.Other),
		strings.Compare(string(a.Relation), string(b.Relation)),
	)
}
