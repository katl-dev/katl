package kubeadmconfig

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// secretFilesRoot is where the secret-files store materialises declared sets
// (ADR-021). It is the only part of /run that kubeadm input may reference.
const secretFilesRoot = "/run/katl/secret-files"

// deniedHostPathPrefixes is the single list of host paths that kubeadm input
// must not reference, whether from a kubeadm document, a kubelet
// configuration or a patch. It is the union of the lists the config and plan
// paths kept separately, so tightening one path never loosens the other.
var deniedHostPathPrefixes = []string{
	"/etc/kubernetes",
	"/etc/passwd",
	"/etc/shadow",
	"/etc/group",
	"/etc/gshadow",
	"/etc/sudoers",
	"/etc/sudoers.d",
	"/etc/pam.d",
	"/etc/security",
	"/etc/ssh",
	"/usr",
	"/boot",
	"/efi",
	"/run",
	"/var/run",
	"/tmp",
	"/var/lib/katl/generations",
	"/var/lib/katl/kubernetes",
	"/var/lib/containerd",
	"/var/lib/kubelet",
}

// ValidateHostPaths rejects any absolute scalar in the YAML document that
// names a denied host path. A path at or below secretFileSets' directories
// under /run/katl/secret-files is allowed only where it is read: in a
// read-only volume's hostPath and mountPath, and as the value of a control
// plane component's extraArgs entry.
func ValidateHostPaths(node *yaml.Node, secretFileSets []string) error {
	return validateHostPaths(node, secretFileSets, nil)
}

// validateHostPaths checks every scalar. exempt lets a caller accept
// context-specific values before the denial list applies, or reject them
// with its own error.
func validateHostPaths(node *yaml.Node, secretFileSets []string, exempt func(path []string, value string) (bool, error)) error {
	if err := rejectYAMLIndirection(node); err != nil {
		return err
	}
	allowed := secretFileScalars(node, nil, secretFileSets, map[*yaml.Node]bool{})
	return walkYAML(node, nil, func(path []string, scalar *yaml.Node) error {
		value := strings.TrimSpace(scalar.Value)
		if value == "" {
			return nil
		}
		if exempt != nil {
			if handled, err := exempt(path, value); handled || err != nil {
				return err
			}
		}
		if allowed[scalar] || !strings.HasPrefix(value, "/") {
			return nil
		}
		return deniedHostPath(value)
	})
}

// rejectYAMLIndirection refuses anchors, aliases, merge keys, explicit tags
// (a !!binary value would decode to a path the text scan never saw) and
// duplicate keys. The walk below checks scalar values in place, so an alias could
// supply a denied path or a merge key could supply readOnly from elsewhere,
// and a duplicate readOnly key leaves the effective value to the YAML decoder.
func rejectYAMLIndirection(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Style&yaml.TaggedStyle != 0 {
		return fmt.Errorf("explicit YAML tags are not supported in kubeadm input (line %d)", node.Line)
	}
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return fmt.Errorf("YAML anchors and aliases are not supported in kubeadm input (line %d)", node.Line)
	}
	if node.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if err := rejectYAMLIndirection(key); err != nil {
				return err
			}
			if key.Tag == "!!merge" || key.Value == "<<" {
				return fmt.Errorf("YAML merge keys are not supported in kubeadm input (line %d)", key.Line)
			}
			if seen[key.Value] {
				return fmt.Errorf("duplicate key %q in kubeadm input (line %d)", key.Value, key.Line)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := rejectYAMLIndirection(child); err != nil {
			return err
		}
	}
	return nil
}

// deniedHostPath returns an error naming the path and the reason when the
// path is on the denial list. The ".." check keeps a lexically cleaned
// secret-files path from escaping into another set or directory.
func deniedHostPath(value string) error {
	cleaned := path.Clean(value)
	for _, denied := range deniedHostPathPrefixes {
		if cleaned != denied && !strings.HasPrefix(cleaned, denied+"/") {
			continue
		}
		reason := "path is reserved for Katl or the host"
		if cleaned == secretFilesRoot || strings.HasPrefix(cleaned, secretFilesRoot+"/") {
			reason = "secret-file paths are allowed only for declared sets, as read-only volumes and extraArgs values, without \"..\""
		}
		return fmt.Errorf("host path %s is denied: %s", value, reason)
	}
	return nil
}

// secretFileScalars collects the scalar nodes that may name a declared
// secret-file path because of their position in the document.
func secretFileScalars(node *yaml.Node, path []string, sets []string, allowed map[*yaml.Node]bool) map[*yaml.Node]bool {
	if len(sets) == 0 || node == nil {
		return allowed
	}
	if node.Kind == yaml.MappingNode {
		fields := map[string]*yaml.Node{}
		for i := 0; i+1 < len(node.Content); i += 2 {
			fields[node.Content[i].Value] = node.Content[i+1]
		}
		if hostPath := fields["hostPath"]; hostPath != nil && hostPath.Kind == yaml.ScalarNode {
			if readOnly := fields["readOnly"]; readOnly != nil && readOnly.Value == "true" && declaredSecretPath(hostPath.Value, sets) {
				allowed[hostPath] = true
				if mount := fields["mountPath"]; mount != nil && mount.Kind == yaml.ScalarNode && declaredSecretPath(mount.Value, sets) {
					allowed[mount] = true
				}
			}
		}
		if len(path) > 0 && path[len(path)-1] == "extraArgs" && fields["name"] != nil {
			if value := fields["value"]; value != nil && value.Kind == yaml.ScalarNode && declaredSecretPath(value.Value, sets) {
				allowed[value] = true
			}
		}
	}
	walkChildren(node, path, func(child *yaml.Node, childPath []string) {
		secretFileScalars(child, childPath, sets, allowed)
	})
	return allowed
}

// declaredSecretPath reports whether value is /run/katl/secret-files/<set>
// or a path below it for a declared set, written without "..".
func declaredSecretPath(value string, sets []string) bool {
	if slices.Contains(strings.Split(value, "/"), "..") {
		return false
	}
	rest, ok := strings.CutPrefix(path.Clean(value), secretFilesRoot+"/")
	if !ok {
		return false
	}
	set, _, _ := strings.Cut(rest, "/")
	return slices.Contains(sets, set)
}

// walkYAML calls visit for every scalar node with its mapping-key path.
// Sequence items share their parent's path.
func walkYAML(node *yaml.Node, path []string, visit func(path []string, scalar *yaml.Node) error) error {
	if node.Kind == yaml.ScalarNode {
		return visit(path, node)
	}
	var err error
	walkChildren(node, path, func(child *yaml.Node, childPath []string) {
		if err == nil {
			err = walkYAML(child, childPath, visit)
		}
	})
	return err
}

func walkChildren(node *yaml.Node, path []string, visit func(child *yaml.Node, path []string)) {
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			visit(child, path)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			visit(node.Content[i+1], append(slices.Clip(path), node.Content[i].Value))
		}
	}
}
