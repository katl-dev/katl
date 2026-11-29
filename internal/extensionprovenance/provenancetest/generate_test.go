package provenancetest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	bundlepb "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	commonpb "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	dssepb "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	rekorpb "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
)

var update = flag.Bool("update", false, "regenerate ../verify/testdata")

func TestGenerate(t *testing.T) {
	temporary := t.TempDir()
	generate(t, temporary)
	golden := filepath.Join("..", "verify", "testdata")
	entries := must(t, os.ReadDir, temporary)
	if *update {
		if err := os.MkdirAll(golden, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			write(t, golden, entry.Name(), read(t, temporary, entry.Name()))
		}
	}

	request := verify.Request{
		Repository:     Repository,
		ManifestDigest: ManifestDigest,
		ReleasedTags: func() (map[string]string, error) {
			return map[string]string{extensionprovenance.WorkflowTagPrefix + "v2026.11.9": ReleasedCommit}, nil
		},
	}
	for _, rootName := range []string{"trusted-root.json", "trusted-root-stale.json"} {
		t.Run(rootName, func(t *testing.T) {
			current := rootName == "trusted-root.json"
			generatedRoot := verify.TrustRoot{Material: parseRoot(t, temporary, rootName), Current: current}
			goldenRoot := verify.TrustRoot{Material: parseRoot(t, golden, rootName), Current: current}
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, "trusted-root") {
					continue
				}
				t.Run(name, func(t *testing.T) {
					got := verify.Classify(generatedRoot, request, verify.Attestation{Data: read(t, temporary, name)})
					want := verify.Classify(goldenRoot, request, verify.Attestation{Data: read(t, golden, name)})
					if got.Class != want.Class {
						t.Fatalf("generated %s (%s), golden %s (%s)", got.Class, got.Reason, want.Class, want.Reason)
					}
				})
			}
		})
	}
}

func generate(t *testing.T, dir string) {
	t.Helper()
	caA, caB := newCA(t), newCA(t)
	rekor, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	logs := rekor.RekorLogs()
	for id, log := range logs {
		log.ID = must(t, hex.DecodeString, id)
	}

	ctKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctKeyDER := must(t, x509.MarshalPKIXPublicKey, any(&ctKey.PublicKey))
	ctLog := fixtureCTLog{key: ctKey, id: sha256.Sum256(ctKeyDER)}
	ctLogs := map[string]*root.TransparencyLog{
		hex.EncodeToString(ctLog.id[:]): {
			ID: ctLog.id[:], BaseURL: "https://ct.localhost", HashFunc: crypto.SHA256,
			PublicKey: &ctKey.PublicKey, SignatureHashFunc: crypto.SHA256, ValidityPeriodStart: caA.root.NotBefore,
		},
	}
	authorities := []root.CertificateAuthority{&root.FulcioCertificateAuthority{
		Root: caA.root, Intermediates: []*x509.Certificate{caA.issuer}, URI: "https://fulcio.localhost",
		ValidityPeriodStart: caA.root.NotBefore,
	}}
	writeRoot(t, dir, "trusted-root.json", authorities, ctLogs, logs)
	// The cached stale root predates the Rekor key. The chain still anchors.
	writeRoot(t, dir, "trusted-root-stale.json", authorities, ctLogs, nil)

	mediaType := must(t, bundle.MediaTypeString, "0.3")
	predicateBytes := read(t, "..", "testdata/predicate.json")
	base, err := extensionprovenance.DecodePredicate(predicateBytes, extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	workflow, _, _ := strings.Cut(base.Workflow.Ref, "@")
	const (
		finalRef  = "refs/tags/" + extensionprovenance.WorkflowTagPrefix + "v2026.11.9"
		rcRef     = "refs/tags/" + extensionprovenance.WorkflowTagPrefix + "v2026.11.10-rc.1"
		otherSHA  = "828d338a9b04221c9cbe286f50cd389f68de4ecf"
		unrelated = "https://github.com/example/extensions/.github/workflows/release.yml@refs/heads/main"
	)
	signingTime := time.Now().UTC().Truncate(time.Second)
	cases := []struct {
		name string
		edit func(*extensionprovenance.Statement)
	}{
		{name: "valid"},
		{name: "valid-rc", edit: func(s *extensionprovenance.Statement) { s.Predicate.Workflow.Ref = workflow + "@" + rcRef }},
		{name: "unrelated-signer", edit: func(s *extensionprovenance.Statement) { s.Predicate.Workflow.Ref = unrelated }},
		{name: "workflow-branch-ref", edit: func(s *extensionprovenance.Statement) { s.Predicate.Workflow.Ref = workflow + "@refs/heads/main" }},
		{name: "workflow-sha-released", edit: func(s *extensionprovenance.Statement) { s.Predicate.Workflow.Ref = workflow + "@" + ReleasedCommit }},
		{name: "workflow-sha-other", edit: func(s *extensionprovenance.Statement) {
			s.Predicate.Workflow = extensionprovenance.Workflow{Ref: workflow + "@" + otherSHA, Revision: otherSHA}
		}},
		{name: "other-predicate", edit: func(s *extensionprovenance.Statement) { s.PredicateType = "https://example.com/other-predicate" }},
		{name: "bad-signature", edit: func(s *extensionprovenance.Statement) { s.Predicate.Workflow.Ref = unrelated }},
		{name: "untrusted-chain"},
		{name: "bad-tlog"},
		{name: "wrong-source", edit: func(s *extensionprovenance.Statement) {
			s.Predicate.Source.Repository = "https://github.com/example/other"
		}},
		{name: "wrong-subject", edit: func(s *extensionprovenance.Statement) { s.Subject[0].Digest.SHA256 = strings.Repeat("f", 64) }},
		{name: "predicate-mismatch"},
		{name: "tier-not-passed", edit: func(s *extensionprovenance.Statement) {
			s.Predicate.Targets = slices.Clone(s.Predicate.Targets)
			s.Predicate.Targets[0].Tiers = slices.Clone(s.Predicate.Targets[0].Tiers)
			s.Predicate.Targets[0].Tiers[0].Result = "not-run"
		}},
	}
	for index, fixture := range cases {
		statement := extensionprovenance.Statement{
			Type:          extensionprovenance.StatementType,
			PredicateType: extensionprovenance.PredicateType,
			Subject: []extensionprovenance.Subject{{
				Name: Repository, Digest: extensionprovenance.SubjectDigest{SHA256: strings.TrimPrefix(ManifestDigest, "sha256:")},
			}},
			Predicate: base,
		}
		statement.Predicate.Workflow.Ref = workflow + "@" + finalRef
		if fixture.edit != nil {
			fixture.edit(&statement)
		}
		authority := caA
		if fixture.name == "untrusted-chain" {
			authority = caB
		}
		leaf, key, err := authority.leaf(int64(index+2), signingTime, statement.Predicate, ctLog)
		if err != nil {
			t.Fatalf("%s: create leaf: %v", fixture.name, err)
		}
		if fixture.name == "predicate-mismatch" {
			statement.Predicate.Source.Ref = "refs/heads/main"
		}
		payload := must(t, json.Marshal, any(statement))
		b := signBundle(t, rekor, mediaType, signingTime, leaf, key, payload)
		switch fixture.name {
		case "bad-signature":
			b.GetDsseEnvelope().Signatures[0].Sig[0] ^= 1
		case "bad-tlog":
			b.VerificationMaterial.TlogEntries[0].InclusionProof.RootHash[0] ^= 1
		}
		data := fixtureJSON(t, b)
		write(t, dir, fixture.name+".json", data)
	}
}

func newCA(t *testing.T) fixtureCA {
	t.Helper()
	cert, key, err := ca.GenerateRootCa()
	if err != nil {
		t.Fatal(err)
	}
	issuer, issuerKey, err := ca.GenerateFulcioIntermediate(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	return fixtureCA{root: cert, issuer: issuer, key: issuerKey}
}

func signBundle(t *testing.T, rekor *ca.VirtualSigstore, mediaType string, at time.Time, leaf *x509.Certificate, leafKey *ecdsa.PrivateKey, payload []byte) *bundle.Bundle {
	t.Helper()
	hash := sha256.Sum256(dsse.PAE(bundle.IntotoMediaType, payload))
	sig, err := ecdsa.SignASN1(rand.Reader, leafKey, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	envelope := &dsse.Envelope{
		PayloadType: bundle.IntotoMediaType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  []dsse.Signature{{Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
	entry, err := rekor.GenerateTlogEntry(leaf, envelope, sig, at.Unix(), true)
	if err != nil {
		t.Fatal(err)
	}

	// GenerateTlogEntry keeps the SET outside its protobuf. The serialized
	// bundle needs the signed promise to use integrated time as an observer.
	logEntry := entry.TransparencyLogEntry()
	logEntry.KindVersion = &rekorpb.KindVersion{Kind: "dsse", Version: "0.0.1"}
	promise := must(t, rekor.RekorSignPayload, tlog.RekorPayload{
		Body:           base64.StdEncoding.EncodeToString(logEntry.CanonicalizedBody),
		LogIndex:       logEntry.LogIndex,
		LogID:          hex.EncodeToString(logEntry.LogId.KeyId),
		IntegratedTime: logEntry.IntegratedTime,
	})
	logEntry.InclusionPromise = &rekorpb.InclusionPromise{SignedEntryTimestamp: promise}

	b, err := bundle.NewBundle(&bundlepb.Bundle{
		MediaType: mediaType,
		VerificationMaterial: &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_Certificate{
				Certificate: &commonpb.X509Certificate{RawBytes: leaf.Raw},
			},
			TlogEntries: []*rekorpb.TransparencyLogEntry{logEntry},
		},
		Content: &bundlepb.Bundle_DsseEnvelope{DsseEnvelope: &dssepb.Envelope{
			PayloadType: envelope.PayloadType, Payload: payload, Signatures: []*dssepb.Signature{{Sig: sig}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeRoot(t *testing.T, dir, name string, authorities []root.CertificateAuthority, ctLogs, rekorLogs map[string]*root.TransparencyLog) {
	t.Helper()
	trust, err := root.NewTrustedRoot(root.TrustedRootMediaType01, authorities, ctLogs, nil, rekorLogs)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, name, fixtureJSON(t, trust))
}

func parseRoot(t *testing.T, dir, name string) *root.TrustedRoot {
	t.Helper()
	return must(t, root.NewTrustedRootFromJSON, read(t, dir, name))
}

func fixtureJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(encoded, '\n')
}

func read(t *testing.T, dir, name string) []byte {
	t.Helper()
	return must(t, os.ReadFile, filepath.Join(dir, name))
}

func write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func must[I, O any](t *testing.T, fn func(I) (O, error), input I) O {
	t.Helper()
	result, err := fn(input)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
