package config

import (
	"testing"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// An agent that reads timeSync receives it on every change, so one that does
// not accept it refuses every configuration apply.
func TestValidateNodeConfigurationChangeAcceptsRenderedTimeSync(t *testing.T) {
	for _, provider := range []string{"", "chronyd.service"} {
		request := configapply.RenderNodeRequest{
			NodeName: "cp-1",
			Manifest: manifest.Manifest{Node: manifest.NodeConfig{
				Identity: manifest.NodeIdentity{Hostname: "cp-1", SSH: manifest.SSHIdentity{AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"}}},
				TimeSync: manifest.TimeSync{Provider: provider},
			}},
			SourceID:       "lab",
			DesiredVersion: "2",
		}
		request.ForThisRelease()
		data, err := configapply.RenderNodeConfigurationChange(request)
		if err != nil {
			t.Fatal(err)
		}

		result := ValidateNodeConfigurationChange(string(data), Options{})

		if !result.Accepted() {
			t.Errorf("provider %q: diagnostics = %v, want accepted", provider, result.Strings())
		}
	}
}
