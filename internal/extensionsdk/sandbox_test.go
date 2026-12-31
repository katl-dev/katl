package extensionsdk

import (
	"net"
	"testing"
)

// The SDK refuses a build script wherever something beyond loopback is up,
// whether or not it can resolve names there.
func TestRequireNoNetwork(t *testing.T) {
	loopback := net.Interface{Name: "lo", Flags: net.FlagUp | net.FlagLoopback}
	for _, tc := range []struct {
		name    string
		found   []net.Interface
		refused bool
	}{
		{"loopback only", []net.Interface{loopback}, false},
		{"a tunnel that is down", []net.Interface{loopback, {Name: "tunl0"}}, false},
		{"a container network", []net.Interface{loopback, {Name: "eth0", Flags: net.FlagUp}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := requireNoNetwork(func() ([]net.Interface, error) { return tc.found, nil })
			if (err != nil) != tc.refused {
				t.Errorf("requireNoNetwork = %v, want refused %v", err, tc.refused)
			}
		})
	}
}
