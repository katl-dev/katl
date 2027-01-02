package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/distribution/reference"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// extensionRegistryClient is replaced by tests that serve their own registry.
var extensionRegistryClient *http.Client

// fetchExtension acquires a bundle for a compilation through the client that
// its admission used.
func fetchExtension(ctx context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
	request.Client = extensionRegistryClient
	return systemextensionbundle.Resolve(ctx, request)
}

// nodeAdmissions is what a node already holds about its extensions.
type nodeAdmissions struct {
	records []extensionprovenance.Record
	// running is the node's selections, and empty for an agent that stores no
	// admission records, which cannot refuse a moved tag.
	running []*agentapi.SystemExtensionStatus
}

type nodeAdmissionReader func(ctx context.Context, node string) (nodeAdmissions, error)

// extensionAdmitter judges the bundle selections of one command with this
// workstation's registry credentials, cache and network.
type extensionAdmitter struct {
	progress io.Writer
	// read is nil when the command reads nothing from nodes.
	read    nodeAdmissionReader
	lookups verify.Lookups
	held    map[string]nodeAdmissions
	// tags and admitted keep one command's resolutions and verdicts, so that a
	// command that compiles once per node fetches what it judged first.
	tags     map[string]string
	admitted map[admittedBundle]admittedVerdict
}

type admittedBundle struct {
	repository     string
	manifestDigest string
	policyDigest   string
}

type admittedVerdict struct {
	record extensionprovenance.Record
	hints  []extensionprovenance.Source
}

var _ configbundle.ExtensionAdmitter = (*extensionAdmitter)(nil)

func newExtensionAdmitter(ctx context.Context, progress io.Writer, read nodeAdmissionReader) *extensionAdmitter {
	if progress == nil {
		progress = io.Discard
	}
	return &extensionAdmitter{
		progress: progress,
		read:     read,
		lookups:  invocationLookups(ctx, progress),
		held:     make(map[string]nodeAdmissions),
		tags:     make(map[string]string),
		admitted: make(map[admittedBundle]admittedVerdict),
	}
}

// invocationLookups makes each lookup at most once, so that an offline
// workstation waits for it once however many records need it, and warns about a
// trust root cache that cannot be written.
func invocationLookups(ctx context.Context, warnings io.Writer) verify.Lookups {
	lookups := extensionAdmissionLookups(ctx)
	trustRoot := lookups.TrustRoot
	lookups.TrustRoot = sync.OnceValue(func() verify.TrustRoot {
		trust := trustRoot()
		if err := trust.CacheWarning(); err != nil {
			fmt.Fprintf(warnings, "warning: %v\n", err)
		}
		return trust
	})
	lookups.ReleasedTags = sync.OnceValues(lookups.ReleasedTags)
	return lookups
}

func (a *extensionAdmitter) ResolveTag(ctx context.Context, ref string) (string, error) {
	if manifestDigest := a.tags[ref]; manifestDigest != "" {
		return manifestDigest, nil
	}
	manifestDigest, err := payloadbundle.ResolveTag(ctx, ref, extensionRegistryClient)
	if err == nil {
		a.tags[ref] = manifestDigest
	}
	return manifestDigest, err
}

// node reads each node once. A node that cannot be read is treated as holding
// nothing.
func (a *extensionAdmitter) node(ctx context.Context, name string) nodeAdmissions {
	held, read := a.held[name]
	if read || a.read == nil {
		return held
	}
	held, err := a.read(ctx, name)
	if err != nil {
		// The command's own contact with the node reports why it cannot be
		// reached, with the remedy.
		fmt.Fprintf(a.progress, "warning: %s: its extension admissions could not be read, so its extensions are admitted again: %v\n", name, err)
		held = nodeAdmissions{}
	}
	a.held[name] = held
	return held
}

func (a *extensionAdmitter) Runs(ctx context.Context, node, ref, manifestDigest string) (bool, error) {
	return slices.ContainsFunc(a.node(ctx, node).running, func(running *agentapi.SystemExtensionStatus) bool {
		return running.GetSubmittedReference() == ref && running.GetOciManifestDigest() == manifestDigest
	}), nil
}

func (a *extensionAdmitter) Recorded(ctx context.Context, node string, repository reference.Named, manifestDigest string, policy extensionprovenance.Policy) (*extensionprovenance.Record, error) {
	records := a.node(ctx, node).records
	index := slices.IndexFunc(records, func(record extensionprovenance.Record) bool {
		return record.Repository == repository.Name() && record.OCIManifestDigest == manifestDigest
	})
	if index < 0 {
		return nil, nil
	}
	switch result := verify.Reverify(records[index], policy, a.lookups); {
	case result.Verified:
		return &records[index], nil
	case result.PolicyMismatch:
		// A changed policy is judged over the evidence the node retained, so
		// that tightening it needs no registry.
		if record, ok := verify.Readmit(records[index], policy, a.lookups, a.writer()); ok {
			return &record, nil
		}
	}
	return nil, nil
}

func (a *extensionAdmitter) writer() extensionprovenance.Writer {
	return extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: version}
}

func (a *extensionAdmitter) Admit(ctx context.Context, repository reference.Named, manifestDigest string, policy extensionprovenance.Policy) (extensionprovenance.Record, []extensionprovenance.Source, error) {
	policyDigest, err := policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		return extensionprovenance.Record{}, nil, err
	}
	key := admittedBundle{repository: repository.Name(), manifestDigest: manifestDigest, policyDigest: policyDigest}
	if verdict, ok := a.admitted[key]; ok {
		return verdict.record, verdict.hints, nil
	}
	subject := fmt.Sprintf("phase=extension-admission repository=%s digest=%s", repository.Name(), manifestDigest)
	fmt.Fprintf(a.progress, "%s status=started\n", subject)
	record, hints, err := verify.CollectAndAdmit(ctx, repository, manifestDigest, policy, a.writer(), a.lookups, extensionRegistryClient, true)
	if err == nil && ctx.Err() == nil {
		fmt.Fprintf(a.progress, "%s verdict=%s\n", subject, record.Verdict)
		a.admitted[key] = admittedVerdict{record: record, hints: hints}
	}
	return record, hints, err
}
