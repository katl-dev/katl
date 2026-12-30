package installer

import (
	"fmt"

	"github.com/katl-dev/katl/internal/runtimecapability"
)

// verifyRuntimeCapabilities refuses, before any disk change, an image whose
// runtime cannot do what the requested configuration needs. The runtime itself
// is asked: installer media and the outer image index cannot speak for an
// overridden runtime.
func verifyRuntimeCapabilities(install *Context) error {
	needs := []runtimecapability.Requirement{
		runtimecapability.EncryptedState(func() (bool, error) {
			return install.Manifest.Install.State.Encrypted(), nil
		}),
		runtimecapability.EncryptedVolumes(func() ([]string, error) {
			var names []string
			for _, volume := range install.Manifest.Install.Volumes {
				if volume.Encrypted() {
					names = append(names, volume.Name)
				}
			}
			return names, nil
		}),
		runtimecapability.SharedKubeletBase(func() (bool, error) {
			return install.KubeadmConfigs[install.Manifest.Node.Kubernetes.Kubeadm.ConfigRef].SharedKubeletBase, nil
		}),
	}
	target := runtimecapability.Target{
		Name:     "the selected runtime",
		NextStep: "use installer media and a target runtime from the KatlOS release matching this katlctl, then retry 'katlctl install apply'; " + diskChangeNote(install),
		Read: func(string) ([]byte, error) {
			return nil, fmt.Errorf("selected runtime payload is not resolved")
		},
	}
	if payload := install.KatlosImage; payload != nil {
		target.Name = "the KatlOS " + payload.Index.Version + " runtime to install"
		target.Read = payload.ReadRuntimeMember
	}
	return runtimecapability.Check(target, needs...)
}
