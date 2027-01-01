package kubernetesrelease

import (
	"errors"
	"testing"
)

func TestCheckKubeletSkew(t *testing.T) {
	for _, test := range []struct {
		kubelet, server string
		want            error
	}{
		{"v1.36.0", "v1.36.4", nil},
		{"v1.36.4", "v1.36.0", nil},
		{"v1.33.9", "v1.36.1+vendor.1", nil},
		{"v1.37.0", "v1.36.9", ErrKubeletNewer},
		{"v2.0.0", "v1.36.0", ErrKubeletNewer},
		{"v1.32.9", "v1.36.1-rc.0", ErrKubeletTooOld},
	} {
		if err := CheckKubeletSkew(test.kubelet, test.server); !errors.Is(err, test.want) {
			t.Errorf("CheckKubeletSkew(%s, %s) = %v, want %v", test.kubelet, test.server, err, test.want)
		}
	}
	if err := CheckKubeletSkew("v1.36.0", "unknown"); err == nil {
		t.Error("an unreadable API server version passed")
	}
}
