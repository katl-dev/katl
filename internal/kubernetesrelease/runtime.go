package kubernetesrelease

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/glibcabi"
	"github.com/katl-dev/katl/internal/pathinventory"
)

// Programs are the programs a Kubernetes payload provides to a node.
var Programs = []string{"kubeadm", "kubelet", "kubectl", "crictl", "ethtool", "socat"}

// MountedPayload is the stable path under which a node that mounts the payload,
// rather than merging it, provides it (ADR-022).
const MountedPayload = "/run/katl/kubernetes"

// CheckProgramLinks checks that an extracted KatlOS runtime root finds each of
// Programs in a mounted payload.
func CheckProgramLinks(runtimeRoot string) error {
	root, err := os.OpenRoot(runtimeRoot)
	if err != nil {
		return fmt.Errorf("open runtime root: %w", err)
	}
	defer root.Close()

	var problems []error
	for _, program := range Programs {
		name := path.Join("usr/bin", program)
		target, err := root.Readlink(name)
		if err != nil {
			problems = append(problems, fmt.Errorf("/%s: is not a link to %s: %w", name, programTarget(program), err))
		} else if target != programTarget(program) {
			problems = append(problems, fmt.Errorf("/%s: links to %s, not %s", name, target, programTarget(program)))
		}
	}
	return errors.Join(problems...)
}

func programTarget(program string) string {
	return path.Join(MountedPayload, "usr/bin", program)
}

const releaseRecordPath = "usr/lib/extension-release.d/extension-release." + imageID

const imageID = "katl-kubernetes"

// ImageFile is the name under which a generation records a payload's image.
const ImageFile = imageID + ".raw"

// NodePaths selects from a payload's inventory what a node that mounts the
// payload takes from it: Units, Programs and the directories above them. A
// published payload holds more, and none of it reaches the node.
func NodePaths(payload pathinventory.Inventory) pathinventory.Inventory {
	taken := slices.Clone(Units)
	for _, program := range Programs {
		taken = append(taken, path.Join("usr/bin", program))
	}
	provided := make(pathinventory.Inventory)
	for _, name := range taken {
		for ; name != "."; name = path.Dir(name) {
			if entry, ok := payload[name]; ok {
				provided[name] = entry
			}
		}
	}
	return provided
}

// Units are the units a payload must hold besides Programs, and the only ones
// KatlOS takes from it.
var Units = []string{
	"usr/lib/systemd/system/kubelet.service",
	"usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf",
}

// optionalPaths are what the payload packages install besides Programs and
// Units.
var optionalPaths = []string{
	// socat's own programs and scripts.
	"usr/bin/filan",
	"usr/bin/procan",
	"usr/bin/socat1",
	"usr/bin/socat-broker.sh",
	"usr/bin/socat-chain.sh",
	"usr/bin/socat-mux.sh",
	"usr/share/bash-completion/completions/ethtool",
	"usr/share/licenses/cri-tools/LICENSE",
	"usr/share/licenses/ethtool/COPYING",
	"usr/share/licenses/ethtool/LICENSE",
	"usr/share/licenses/kubeadm/LICENSE",
	"usr/share/licenses/kubectl/LICENSE",
	"usr/share/licenses/kubelet/LICENSE",
	"usr/share/metainfo/org.kernel.software.network.ethtool.metainfo.xml",
}

// publishedExtraPaths are mkosi's own SSH units. Bundles published between
// 2026-11-25 and this check hold them and cannot be replaced, so only a
// published bundle may.
var publishedExtraPaths = []string{
	"usr/lib/systemd/system-preset/80-mkosi-ssh.preset",
	"usr/lib/systemd/system/ssh.socket",
	"usr/lib/systemd/system/ssh@.service",
}

var buildIDLink = regexp.MustCompile(`^usr/lib/\.build-id/[0-9a-f]{2}/[0-9a-f]+$`)

// RuntimeCheck is one decision whether a Kubernetes payload works on a KatlOS
// root.
type RuntimeCheck struct {
	// Payload and Root are the extracted file trees.
	Payload, Root string
	// Published permits what immutable published bundles already hold.
	Published bool
}

// Run returns an error with one line per problem, each naming the path, the
// cause and the KatlOS version of the root.
func (c RuntimeCheck) Run() error {
	payload, err := os.OpenRoot(c.Payload)
	if err != nil {
		return fmt.Errorf("open payload: %w", err)
	}
	defer payload.Close()
	root, err := os.OpenRoot(c.Root)
	if err != nil {
		return fmt.Errorf("open runtime root: %w", err)
	}
	defer root.Close()
	host, err := readRelease(root, "usr/lib/os-release")
	if err != nil {
		return fmt.Errorf("read runtime root os-release: %w", err)
	}
	version := host[extensionrecord.VersionID]
	if version == "" {
		return errors.New("runtime root os-release has no VERSION_ID")
	}

	var problems []error
	report := func(name, format string, args ...any) {
		problems = append(problems, fmt.Errorf("/%s: %s (KatlOS %s)", name, fmt.Sprintf(format, args...), version))
	}
	present := make(map[string]bool)
	err = fs.WalkDir(payload.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		allowed := c.allows(name, entry.Type())
		if !allowed {
			report(name, "is not a path a Kubernetes payload may hold")
		}
		if existing, err := root.Lstat(name); err == nil {
			if !(entry.IsDir() && existing.IsDir()) && !linksProgram(root, name) {
				report(name, "replaces a path of the root")
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			report(name, "cannot be compared with the root: %v", err)
		}

		switch {
		case entry.IsDir():
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := payload.Readlink(name)
			if err != nil {
				return err
			}
			// An absolute target is read from the node's root, not the payload.
			if path.IsAbs(target) || !filepath.IsLocal(path.Join(path.Dir(name), target)) {
				report(name, "links to %s, outside the payload", target)
				return nil
			}
			if info, err := payload.Stat(name); err != nil || !info.Mode().IsRegular() {
				report(name, "links to %s, which is not a file in the payload", target)
				return nil
			}
			present[name] = true
		case entry.Type().IsRegular():
			present[name] = true
			causes, err := glibcabi.LoadProblems(payload, root, name)
			if err != nil {
				return err
			}
			for _, cause := range causes {
				report(name, "%s", cause)
			}
		default:
			report(name, "is not a file, directory or link")
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("read payload: %w", err)
	}

	for _, name := range requiredPaths() {
		if !present[name] {
			report(name, "is missing from the payload")
		}
	}
	if present[releaseRecordPath] {
		record, err := readRelease(payload, releaseRecordPath)
		if err != nil {
			report(releaseRecordPath, "cannot be read: %v", err)
		} else {
			for _, field := range []extensionrecord.Field{extensionrecord.ID, extensionrecord.SysextLevel} {
				if record[field] == "" || record[field] != host[field] {
					report(releaseRecordPath, "has %s=%q, but the root has %q", field, record[field], host[field])
				}
			}
		}
	}
	return errors.Join(problems...)
}

func (c RuntimeCheck) allows(name string, kind fs.FileMode) bool {
	if buildIDLink.MatchString(name) {
		return kind&fs.ModeSymlink != 0
	}
	paths := append(requiredPaths(), optionalPaths...)
	if c.Published {
		paths = append(paths, publishedExtraPaths...)
	}
	if kind.IsDir() {
		if name == "usr/lib/.build-id" || path.Dir(name) == "usr/lib/.build-id" {
			return true
		}
		return slices.ContainsFunc(paths, func(allowed string) bool { return strings.HasPrefix(allowed, name+"/") })
	}
	return slices.Contains(paths, name)
}

func requiredPaths() []string {
	paths := append([]string{releaseRecordPath}, Units...)
	for _, program := range Programs {
		paths = append(paths, path.Join("usr/bin", program))
	}
	return paths
}

// linksProgram reports whether the root's path is the link through which a node
// finds a program of a mounted payload.
func linksProgram(root *os.Root, name string) bool {
	if path.Dir(name) != "usr/bin" || !slices.Contains(Programs, path.Base(name)) {
		return false
	}
	target, err := root.Readlink(name)
	return err == nil && target == programTarget(path.Base(name))
}

func readRelease(tree *os.Root, name string) (extensionrecord.Record, error) {
	data, err := tree.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return extensionrecord.Parse(data)
}
