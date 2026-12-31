package kubeconfig

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

type Credentials struct {
	CertificateAuthorityData string
	ClientCertificateData    string
	ClientKeyData            string
}

// ParseCredentials reads embedded credentials without following file references
// or executing credential plugins supplied by a remote node.
func ParseCredentials(data []byte) (Credentials, error) {
	var config kubeconfigObject
	if err := yaml.Unmarshal(data, &config); err != nil {
		return Credentials{}, fmt.Errorf("parse admin kubeconfig: %w", err)
	}
	selected, err := selectedContext(config)
	if err != nil {
		return Credentials{}, fmt.Errorf("admin kubeconfig %w", err)
	}
	var result Credentials
	clusters, users := 0, 0
	for _, entry := range config.Clusters {
		if entry.Name == selected.Cluster {
			clusters++
			result.CertificateAuthorityData = strings.TrimSpace(entry.Cluster.CertificateAuthorityData)
		}
	}
	for _, entry := range config.Users {
		if entry.Name == selected.User {
			users++
			result.ClientCertificateData = strings.TrimSpace(entry.User.ClientCertificateData)
			result.ClientKeyData = strings.TrimSpace(entry.User.ClientKeyData)
		}
	}
	if clusters != 1 || users != 1 || result.CertificateAuthorityData == "" || result.ClientCertificateData == "" || result.ClientKeyData == "" {
		return Credentials{}, fmt.Errorf("admin kubeconfig is missing unambiguous embedded credential data")
	}
	return result, nil
}

// TokenCredentials address an API server with an embedded CA and bearer token,
// the form of kubeadm discovery and bootstrap kubeconfigs.
type TokenCredentials struct {
	Server               string
	CertificateAuthority []byte
	Token                string
}

// ParseTokenCredentials reads them without following file references or
// executing credential plugins.
func ParseTokenCredentials(data []byte) (TokenCredentials, error) {
	var config kubeconfigObject
	if err := yaml.Unmarshal(data, &config); err != nil {
		return TokenCredentials{}, fmt.Errorf("parse token kubeconfig: %w", err)
	}
	selected, err := selectedContext(config)
	if err != nil {
		return TokenCredentials{}, fmt.Errorf("token kubeconfig %w", err)
	}
	var result TokenCredentials
	for _, entry := range config.Clusters {
		if entry.Name == selected.Cluster {
			result.Server = strings.TrimSpace(entry.Cluster.Server)
			result.CertificateAuthority, err = base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Cluster.CertificateAuthorityData))
			if err != nil {
				return TokenCredentials{}, fmt.Errorf("decode certificate authority: %w", err)
			}
		}
	}
	for _, entry := range config.Users {
		if entry.Name == selected.User {
			result.Token = strings.TrimSpace(entry.User.Token)
		}
	}
	if result.Server == "" || len(result.CertificateAuthority) == 0 || result.Token == "" {
		return TokenCredentials{}, fmt.Errorf("token kubeconfig is missing its server, certificate authority or token")
	}
	return result, nil
}

func selectedContext(config kubeconfigObject) (context, error) {
	if config.CurrentContext == "" && len(config.Clusters) == 1 && len(config.Users) == 1 {
		return context{Cluster: config.Clusters[0].Name, User: config.Users[0].Name}, nil
	}
	var selected context
	found := false
	for _, entry := range config.Contexts {
		if entry.Name == config.CurrentContext {
			if found {
				return context{}, fmt.Errorf("has duplicate current contexts")
			}
			selected, found = entry.Context, true
		}
	}
	if !found {
		return context{}, fmt.Errorf("current context was not found")
	}
	return selected, nil
}

// ClientCertificate decodes the leaf of the embedded client certificate.
func (c Credentials) ClientCertificate() (*x509.Certificate, error) {
	data, err := base64.StdEncoding.DecodeString(c.ClientCertificateData)
	if err != nil {
		return nil, fmt.Errorf("decode client certificate: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("decode client certificate: no PEM certificate")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse client certificate: %w", err)
	}
	return certificate, nil
}
