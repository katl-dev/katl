package kubernetesrelease

import (
	"errors"
	"fmt"
	"strings"
)

// ErrKubeletNewer and ErrKubeletTooOld say which side of the supported
// version skew a kubelet falls on, so callers can name the remedy.
var (
	ErrKubeletNewer  = errors.New("kubelet is newer than the API server")
	ErrKubeletTooOld = errors.New("kubelet is more than three minor versions older than the API server")
)

// CheckKubeletSkew applies the Kubernetes version skew policy between a kubelet
// and the API server it talks to. Patch versions are free to differ. The API
// server version may carry build or prerelease metadata, as /version reports it.
func CheckKubeletSkew(kubelet, apiServer string) error {
	server, _, _ := strings.Cut(apiServer, "+")
	server, _, _ = strings.Cut(server, "-")
	serverVersion, err := parseVersion(strings.TrimSpace(server))
	if err != nil {
		return fmt.Errorf("invalid API server version %q", apiServer)
	}
	kubeletVersion, err := parseVersion(strings.TrimSpace(kubelet))
	if err != nil {
		return fmt.Errorf("invalid kubelet version: %w", err)
	}
	switch {
	case kubeletVersion[0] > serverVersion[0] || kubeletVersion[0] == serverVersion[0] && kubeletVersion[1] > serverVersion[1]:
		return ErrKubeletNewer
	case kubeletVersion[0] < serverVersion[0] || serverVersion[1]-kubeletVersion[1] > 3:
		return ErrKubeletTooOld
	}
	return nil
}
