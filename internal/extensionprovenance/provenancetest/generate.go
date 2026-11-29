// Package provenancetest contains fixture inputs and certificate generation
// for the offline verifier tests.
package provenancetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"math/big"
	"net/url"
	"time"

	ct "github.com/google/certificate-transparency-go"
	"github.com/google/certificate-transparency-go/tls"
	ctx509 "github.com/google/certificate-transparency-go/x509"
	"github.com/google/certificate-transparency-go/x509util"
	"github.com/katl-dev/katl/internal/extensionprovenance"
)

const (
	Repository     = "ghcr.io/example/extensions/tailscale"
	ManifestDigest = "sha256:5f0c3a9d1b7e4c2a8d6f0b3e9a1c7d5e2f4b6a8c0d1e3f5a7b9c1d3e5f7a9b1c"
	ReleasedCommit = "899531e0f885501b5b8520a9bd95bc83345eaa5b"
)

type fixtureCA struct {
	root, issuer *x509.Certificate
	key          *ecdsa.PrivateKey
}

type fixtureCTLog struct {
	key *ecdsa.PrivateKey
	id  [sha256.Size]byte
}

func (ca fixtureCA) leaf(serial int64, at time.Time, predicate extensionprovenance.Predicate, log fixtureCTLog) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	san, err := url.Parse(predicate.Workflow.Ref)
	if err != nil {
		return nil, nil, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		NotBefore:    at.Add(-30 * time.Second),
		NotAfter:     at.Add(10 * time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		URIs:         []*url.URL{san},
	}
	// Fulcio's deprecated issuer extension contains raw bytes. The remaining
	// extensions contain DER-encoded strings.
	leaf.ExtraExtensions = []pkix.Extension{
		{Id: fulcioOID(1), Value: []byte(extensionprovenance.OIDCIssuer)},
	}
	for index, value := range []string{
		extensionprovenance.OIDCIssuer,
		predicate.Workflow.Ref,
		predicate.Workflow.Revision,
		extensionprovenance.RunnerEnvironment,
		predicate.Source.Repository,
		predicate.Source.Commit,
		predicate.Source.Ref,
	} {
		encoded, err := asn1.MarshalWithParams(value, "utf8")
		if err != nil {
			return nil, nil, err
		}
		leaf.ExtraExtensions = append(leaf.ExtraExtensions, pkix.Extension{Id: fulcioOID(8 + index), Value: encoded})
	}

	extensions := leaf.ExtraExtensions
	leaf.ExtraExtensions = append(extensions, pkix.Extension{
		Id: asn1.ObjectIdentifier(ctx509.OIDExtensionCTPoison), Critical: true, Value: asn1.NullBytes,
	})
	precert, err := x509.CreateCertificate(rand.Reader, leaf, ca.issuer, &leafKey.PublicKey, ca.key)
	if err != nil {
		return nil, nil, err
	}
	sct, err := log.signPrecertificate(at, precert, ca.issuer.Raw)
	if err != nil {
		return nil, nil, err
	}
	// The SCT is embedded in the final certificate in place of the poison extension.
	leaf.ExtraExtensions = append(extensions, sct)
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca.issuer, &leafKey.PublicKey, ca.key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, leafKey, err
}

func fulcioOID(extension int) asn1.ObjectIdentifier {
	return asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, extension}
}

func (log fixtureCTLog) signPrecertificate(at time.Time, precert, issuer []byte) (pkix.Extension, error) {
	sct := &ct.SignedCertificateTimestamp{
		SCTVersion: ct.V1,
		LogID:      ct.LogID{KeyID: log.id},
		Timestamp:  uint64(at.UnixMilli()),
	}
	chain := []ct.ASN1Cert{{Data: precert}, {Data: issuer}}
	leaf, err := ct.MerkleTreeLeafFromRawChain(chain, ct.PrecertLogEntryType, sct.Timestamp)
	if err != nil {
		return pkix.Extension{}, err
	}
	input, err := ct.SerializeSCTSignatureInput(*sct, ct.LogEntry{Leaf: *leaf})
	if err != nil {
		return pkix.Extension{}, err
	}
	hash := sha256.Sum256(input)
	signature, err := ecdsa.SignASN1(rand.Reader, log.key, hash[:])
	if err != nil {
		return pkix.Extension{}, err
	}
	sct.Signature = ct.DigitallySigned{
		Algorithm: tls.SignatureAndHashAlgorithm{Hash: tls.SHA256, Signature: tls.ECDSA},
		Signature: signature,
	}
	list, err := x509util.MarshalSCTsIntoSCTList([]*ct.SignedCertificateTimestamp{sct})
	if err != nil {
		return pkix.Extension{}, err
	}
	encoded, err := tls.Marshal(*list)
	if err != nil {
		return pkix.Extension{}, err
	}
	value, err := asn1.Marshal(encoded)
	return pkix.Extension{Id: asn1.ObjectIdentifier(ctx509.OIDExtensionCTSCT), Value: value}, err
}
