package redact

import "regexp"

const (
	// DiscoveryHashFlag is the kubeadm flag whose value is a discovery hash.
	// Callers that redact argv one element at a time lose the flag as context
	// and must replace its value with DiscoveryHashMarker themselves.
	DiscoveryHashFlag   = "--discovery-token-ca-cert-hash"
	DiscoveryHashMarker = "[REDACTED DISCOVERY TOKEN HASH]"
)

var (
	// A kubeadm discovery hash has the same form as any content digest, so only
	// its context identifies it: the join flag, the caCertHashes field of a
	// JoinConfiguration, or kubeadm's unpinned public key error. The context
	// covers every digest that follows it as a list.
	discoveryHashes = regexp.MustCompile(`(?i)(?:ca[-_ ]?cert(?:ificate)?s?[-_ ]?hash(?:es)?|public keys?)(?:(?:\\+[nrt]|[\s"'=:,\[\]\\-])*sha256:[a-f0-9]{64}\b)+`)
	sha256Digest    = regexp.MustCompile(`(?i)sha256:[a-f0-9]{64}\b`)
)

// DiscoveryHashes replaces kubeadm discovery hashes in text. Other digests,
// such as those in OCI references and manifest URLs, are left as written.
func DiscoveryHashes(text string) string {
	return discoveryHashes.ReplaceAllStringFunc(text, func(match string) string {
		return sha256Digest.ReplaceAllLiteralString(match, DiscoveryHashMarker)
	})
}
