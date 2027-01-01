package redact

import (
	"strings"
	"testing"
)

func TestDiscoveryHashes(t *testing.T) {
	digest := "sha256:" + strings.Repeat("0123456789abcdef", 4)
	marked := func(text string) string { return strings.ReplaceAll(text, "DIGEST", DiscoveryHashMarker) }
	input := func(text string) string { return strings.ReplaceAll(text, "DIGEST", digest) }

	for name, text := range map[string]string{
		"join flag":              "kubeadm join api:6443 --discovery-token-ca-cert-hash DIGEST --control-plane",
		"join flag with equals":  "--discovery-token-ca-cert-hash=DIGEST,DIGEST",
		"continued command line": "--token x \\\n\t--discovery-token-ca-cert-hash \\\n\tDIGEST",
		"quoted argv":            `["--discovery-token-ca-cert-hash","DIGEST"]`,
		"label without dashes":   "discovery-token-ca-cert-hash DIGEST",
		"YAML list":              "discovery:\n  bootstrapToken:\n    caCertHashes:\n    - DIGEST\n    - \"DIGEST\"\n",
		"JSON list":              `{"caCertHashes":["DIGEST", "DIGEST"]}`,
		"escaped YAML in JSON":   `{"config":"caCertHashes:\n- DIGEST\n- DIGEST"}`,
		"unpinned public key":    `none of the public keys "DIGEST" are pinned`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := DiscoveryHashes(input(text)), marked(text); got != want {
				t.Fatalf("DiscoveryHashes() = %q, want %q", got, want)
			}
		})
	}

	for name, text := range map[string]string{
		"OCI reference":         "pull ghcr.io/katl-dev/extensions/chrony@DIGEST: connection refused",
		"manifest URL":          "fetch https://ghcr.io/v2/katl-dev/kubernetes/manifests/DIGEST: HTTP 503",
		"recovery message":      "payload digest DIGEST does not match; restage DIGEST",
		"digest field":          `{"manifestDigest":"DIGEST"}`,
		"digest after the hash": "caCertHashes: [] image DIGEST",
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := DiscoveryHashes(input(text)), input(text); got != want {
				t.Fatalf("DiscoveryHashes() = %q, want %q", got, want)
			}
		})
	}
}
