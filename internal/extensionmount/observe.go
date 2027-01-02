package extensionmount

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/kubernetesrelease"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// Observe compares every extension of generation id with what the node has
// merged and mounted, as the boot check does: a mount counts only if it is
// backed by the file that the generation records. It fails when the comparison
// cannot be made.
func Observe(ctx context.Context, root, id string, run generation.MergeRunner) (generation.MergeObservation, error) {
	observation, err := generation.ObserveMerge(ctx, root, id, run)
	if err != nil {
		return generation.MergeObservation{}, err
	}
	return observeMounted(root, observation, false)
}

// ObserveRunning is Observe for a system that has run on since boot. A live
// change leaves an unchanged extension mounted from another generation's copy,
// so any backing file with the selected digest counts.
func ObserveRunning(ctx context.Context, root, id string, run generation.MergeRunner) (generation.MergeObservation, error) {
	observation, err := generation.ObserveRunningMerge(ctx, root, id, run)
	if err != nil {
		return generation.MergeObservation{}, err
	}
	return observeMounted(root, observation, true)
}

// CheckRunning fails when one of the extensions named by ids, which generation
// id mounts, is not provided as ObserveRunning requires. An id that the
// generation does not mount passes. A live change calls it before it starts the
// units of what it mounted, while the payloads it replaces are still mounted.
func CheckRunning(root, id string, ids []string) error {
	mounted, err := mountedExtensions(root, id)
	if err != nil {
		return err
	}
	var failures []string
	for _, extension := range mounted {
		if !slices.Contains(ids, extension.ID) {
			continue
		}
		observed, _, err := observeExtension(root, extension, true)
		if err != nil {
			return fmt.Errorf("check mounted extension %s: %w", extension.ID, err)
		}
		for _, reason := range observed {
			failures = append(failures, fmt.Sprintf("extension %s: %s", extension.ID, reason))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("the mounted extensions differ from the selection of generation %s: %s", id, strings.Join(failures, "; "))
	}
	return nil
}

func mountedExtensions(root, id string) ([]generation.MountedExtension, error) {
	spec, _, err := generation.ReadGeneration(root, id)
	if err != nil {
		return nil, err
	}
	return generation.MountedExtensions(root, id, spec.Sysexts)
}

// observeMounted adds the verdict on every mounted extension, and on whatever is
// mounted or linked that the generation does not select, to observation.
func observeMounted(root string, observation generation.MergeObservation, running bool) (generation.MergeObservation, error) {
	mounted, err := mountedExtensions(root, observation.GenerationID)
	if err != nil {
		return generation.MergeObservation{}, err
	}
	selected := map[string]bool{}
	// unread holds the extensions whose entries could not be listed, so that
	// their command links are not also reported as unselected.
	unread := map[string]bool{}
	commands := map[string]bool{}
	for _, extension := range mounted {
		selected[extension.ID] = true
		failures, provided, err := observeExtension(root, extension, running)
		if err != nil {
			return generation.MergeObservation{}, fmt.Errorf("observe mounted extension %s: %w", extension.ID, err)
		}
		if provided == nil {
			unread[extension.ID] = true
		} else {
			for name := range provided.commands {
				commands[name] = true
			}
		}
		observation.AddMounted(extension.ID, extension.Ref.SHA256, failures...)
	}

	// A live change that could not release a mount leaves it until the next
	// boot. Nothing is provided from it unless it is linked, which is checked
	// on a running system too.
	if !running {
		unselected, err := unselectedMounts(root, selected)
		if err != nil {
			return generation.MergeObservation{}, err
		}
		for _, mount := range unselected {
			observation.AddMounted(mountName(mount), "", fmt.Sprintf("%s is mounted but not selected", mount))
		}
	}
	prefixes, err := links(root, prefixDir)
	if err != nil {
		return generation.MergeObservation{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(prefixes)) {
		if !selected[name] {
			observation.AddMounted(name, "", fmt.Sprintf("%s is linked but not selected", path.Join(prefixDir, name)))
		}
	}
	provided, err := links(root, commandDir)
	if err != nil {
		return generation.MergeObservation{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(provided)) {
		owner := commandOwner(name, provided[name])
		if !commands[name] && !unread[owner] {
			observation.AddMounted(owner, "", fmt.Sprintf("%s is linked but not selected", path.Join(commandDir, name)))
		}
	}
	var claimed []string
	for _, extension := range mounted {
		claimed = append(claimed, extension.ReplacedUnits...)
	}
	// Host configuration masks units in /etc, so a replaceable unit masked here
	// was masked for an extension.
	for _, unit := range targetfacts.ExtensionPolicy().ReplaceableUnits {
		if !slices.Contains(claimed, unit) && linksTo(filepath.Join(root, unitDir, unit), maskTarget) {
			observation.AddMounted(unit, "", "is masked but no selected extension replaces it")
		}
	}
	return observation, nil
}

// observeExtension returns why extension is not provided as selected, and the
// entries its image holds. The entries are nil when the image could not be read.
func observeExtension(root string, extension generation.MountedExtension, running bool) ([]string, *entries, error) {
	mount := MountPoint(extension)
	info, mounted, err := readMount(root, mount)
	if err != nil {
		return nil, nil, err
	}
	if !mounted {
		return []string{"selected but not mounted"}, nil, nil
	}
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
	}
	for _, option := range []string{"ro", "nodev", "nosuid"} {
		if !slices.Contains(info.options, option) {
			fail("%s is not %s", mount, option)
		}
	}
	backing, err := checkBacking(root, info, extension.Ref, running)
	if err != nil {
		fail("cannot identify the image mounted at %s: %v", mount, err)
	} else if backing != "" {
		fail("%s is mounted from %s, want %s", mount, backing, extension.Ref.Path)
	}

	content := filepath.Join(root, mount)
	var provided entries
	if extension.ID == generation.KubernetesExtensionName {
		provided = kubernetesEntries()
		holds, err := holdsPayload(root, mount)
		if err != nil {
			return nil, nil, err
		}
		if !holds {
			fail("%s does not hold the selected payload", kubernetesrelease.MountedPayload)
		}
	} else {
		if provided, err = imageEntries(content, extension.ID); err != nil {
			fail("cannot read the entries of the image: %v", err)
			return failures, nil, nil
		}
		private := path.Join(mount, extensionrecord.Prefix(extension.ID))
		_, err := os.Stat(filepath.Join(root, private))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		if err == nil {
			link := path.Join(prefixDir, extension.ID)
			if !linksTo(filepath.Join(root, link), private) {
				fail("%s does not link to %s", link, private)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(provided.commands)) {
		link := path.Join(commandDir, name)
		if !linksTo(filepath.Join(root, link), provided.commands[name]) {
			fail("%s does not link to %s", link, provided.commands[name])
		}
	}
	for _, name := range provided.unitFiles {
		want, err := os.ReadFile(filepath.Join(content, imageUnitDir, name))
		if err != nil {
			fail("cannot read unit %s of the image: %v", name, err)
			continue
		}
		unit := path.Join(unitDir, name)
		holds, err := holdsFile(filepath.Join(root, unit), want)
		if err != nil {
			return nil, nil, err
		}
		if !holds {
			fail("%s is not the unit of the image", unit)
		}
	}
	for _, unit := range extension.ReplacedUnits {
		// Anything but the mask, a unit file included, leaves the unit loadable.
		mask := path.Join(unitDir, unit)
		if !linksTo(filepath.Join(root, mask), maskTarget) {
			fail("replaced unit %s is not masked", unit)
		}
	}
	return failures, &provided, nil
}

func linksTo(link, target string) bool {
	existing, err := os.Readlink(link)
	return err == nil && existing == target
}

// checkBacking returns the file behind the mount when it is not the selected
// one, and "" when it is.
func checkBacking(root string, info mountInfo, ref generation.ExtensionRef, running bool) (string, error) {
	number, _, _ := strings.Cut(info.source, " ")
	device, file, err := loopDevice(root, number)
	if err != nil {
		return "", err
	}
	// The mount owner verified the recorded file before it mounted it.
	want, err := os.Stat(filepath.Join(root, ref.Path))
	if err != nil {
		return "", err
	}
	got, err := os.Stat(filepath.Join(root, file))
	if err == nil && os.SameFile(got, want) {
		return "", nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Read through the device: the file of a pruned generation has no path.
	if running && generation.VerifyFileSHA256(filepath.Join(root, "dev", device), ref.SHA256) == nil {
		return "", nil
	}
	return file, nil
}

// loopDevice returns the loop device behind the block device with this number,
// directly, through a partition or through a device-mapper target, and the path
// of the file that backs it.
func loopDevice(root, number string) (name, file string, err error) {
	dir, err := filepath.EvalSymlinks(filepath.Join(root, "sys/dev/block", number))
	if err != nil {
		return "", "", err
	}
	for {
		lower, err := os.ReadDir(filepath.Join(dir, "slaves"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		if len(lower) == 0 {
			break
		}
		if dir, err = filepath.EvalSymlinks(filepath.Join(dir, "slaves", lower[0].Name())); err != nil {
			return "", "", err
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "partition")); err == nil {
		dir = filepath.Dir(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "loop/backing_file"))
	if err != nil {
		return "", "", err
	}
	return filepath.Base(dir), strings.TrimSuffix(string(data), "\n"), nil
}

// unselectedMounts returns the mounts of extensions that are not in selected,
// without what is mounted inside them. Several payloads of one extension can be
// mounted at once, and its links select one.
func unselectedMounts(root string, selected map[string]bool) ([]string, error) {
	all, err := mountPoints(root)
	if err != nil {
		return nil, err
	}
	slices.Sort(all)
	var unselected []string
	for _, mount := range slices.Compact(all) {
		if !strings.HasPrefix(mount, mountRoot+"/") && mount != kubernetesrelease.MountedPayload {
			continue
		}
		within := slices.ContainsFunc(unselected, func(parent string) bool { return strings.HasPrefix(mount, parent+"/") })
		if !selected[mountName(mount)] && !within {
			unselected = append(unselected, mount)
		}
	}
	return unselected, nil
}

// mountName returns the extension that mount belongs to.
func mountName(mount string) string {
	if mount == kubernetesrelease.MountedPayload {
		return generation.KubernetesExtensionName
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(mount, mountRoot+"/"), "/")
	return name
}

// commandOwner returns the extension into whose prefix a command link leads, or
// the command's own name.
func commandOwner(name, target string) string {
	if rest, ok := strings.CutPrefix(target, "/"+extensionrecord.PrefixRoot+"/"); ok {
		owner, _, _ := strings.Cut(rest, "/")
		return owner
	}
	return name
}

// links returns the entries of dir and what each links to. Hidden names are
// those of a link being replaced.
func links(root, dir string) (map[string]string, error) {
	listed, err := os.ReadDir(filepath.Join(root, dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for _, entry := range listed {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		target, err := os.Readlink(filepath.Join(root, dir, entry.Name()))
		if err != nil && !errors.Is(err, syscall.EINVAL) {
			return nil, err
		}
		found[entry.Name()] = target
	}
	return found, nil
}
