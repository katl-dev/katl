package generation

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
)

func TestGenerationAdmissionPublication(t *testing.T) {
	root := t.TempDir()
	record := abRecord(t, "admissions", "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC))
	spec := SpecFromRecord(record)
	status, err := NewGenerationStatus(spec, CommitStateCandidate, BootStatePending, HealthStateUnknown, record.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	policyDigest, err := (extensionprovenance.Policy{}).Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	first := extensionprovenance.Record{
		Repository: "first.example/extension", OCIManifestDigest: "sha256:" + strings.Repeat("a", 64), PolicyDigest: policyDigest,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
	second := first
	second.Repository = "second.example/extension"
	dir, err := GenerationDir(root, spec.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGeneration(root, spec, status, first, first); err == nil {
		t.Fatal("published duplicate admissions")
	}
	if _, err := os.Stat(filepath.Join(dir, "spec.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spec published before admissions: %v", err)
	}
	if err := WriteGeneration(root, spec, status, second, first); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadExtensionAdmissions(root, spec.GenerationID)
	if err != nil || len(loaded.Records) != 2 || loaded.Records[0].Repository != first.Repository || loaded.Records[1].Repository != second.Repository {
		t.Fatalf("same manifest at two repositories: %#v, %v", loaded, err)
	}
	if err := WriteGeneration(root, spec, status, first, second); err != nil {
		t.Fatalf("repeat publication: %v", err)
	}
	if err := WriteGeneration(root, spec, status, first); err == nil {
		t.Fatal("published generation allowed a record to be removed")
	}
	observed, _, err := ReadGeneration(root, spec.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if digest, err := CanonicalSpecDigest(observed); err != nil || digest != status.SpecDigest {
		t.Fatalf("published spec digest = %q, want %q (%v)", digest, status.SpecDigest, err)
	}

	path := filepath.Join(dir, "extension-admissions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"records":`), []byte(`"extra": false, "records":`), 1)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExtensionAdmissions(root, spec.GenerationID); err == nil || !strings.Contains(err.Error(), `unknown field "extra"`) {
		t.Fatalf("strict admission decoder error = %v", err)
	}
}

func TestGenerationPublication(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "repeat"
		if interrupted {
			name = "interrupted"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			record := abRecord(t, "publish", "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC))
			spec := SpecFromRecord(record)
			status, err := NewGenerationStatus(spec, CommitStateCandidate, BootStatePending, HealthStateUnknown, record.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteGeneration(root, spec, status); err != nil {
				t.Fatal(err)
			}
			dir, err := GenerationDir(root, spec.GenerationID)
			if err != nil {
				t.Fatal(err)
			}
			if interrupted {
				if err := os.Remove(filepath.Join(dir, "status.json")); err != nil {
					t.Fatal(err)
				}
				if _, _, err := ReadGeneration(root, spec.GenerationID); err == nil {
					t.Fatal("incomplete generation is readable")
				}
			}

			if err := WriteGeneration(root, spec, status); err != nil {
				t.Fatalf("resume publication: %v", err)
			}
			_, observed, err := ReadGeneration(root, spec.GenerationID)
			if err != nil {
				t.Fatal(err)
			}
			if observed.CommitState != CommitStateCandidate {
				t.Fatalf("state = %s", observed.CommitState)
			}

			committed := status
			committed.CommitState = CommitStateCommitted
			committed.UpdatedAt = committed.UpdatedAt.Add(time.Second)
			if err := WriteGenerationStatus(root, spec, committed); err != nil {
				t.Fatal(err)
			}
			if err := WriteGeneration(root, spec, status); err != nil {
				t.Fatalf("repeat after progress: %v", err)
			}
			_, observed, err = ReadGeneration(root, spec.GenerationID)
			if err != nil {
				t.Fatal(err)
			}
			if observed.CommitState != CommitStateCommitted {
				t.Fatal("publication reset existing progress")
			}

			changed := spec
			changed.RuntimeVersion = "different"
			changedStatus, err := NewGenerationStatus(changed, CommitStateCandidate, BootStatePending, HealthStateUnknown, record.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteGeneration(root, changed, changedStatus); err == nil {
				t.Fatal("conflicting generation replaced immutable spec")
			}
		})
	}
}

func TestPromoteLiveRepeat(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	writeBootHealthGeneration(t, root, "old", "", CommitStateCommitted, BootStateGood, HealthStateHealthy, now.Add(-time.Hour))
	writeBootHealthGeneration(t, root, "new", "old", CommitStateCandidate, BootStatePending, HealthStateUnknown, now.Add(-time.Minute))
	writeBootHealthFallback(t, root, "new")
	writeBootHealthSelection(t, root, BootSelectionRecord{APIVersion: APIVersion, Kind: BootSelectionKind, DefaultGenerationID: "old", DefaultBootEntry: "loader/entries/katl-old.conf", BootedGenerationID: "old", UpdatedAt: now})
	m, efi := moverOn(t, root, "old")
	request := LivePromotionRequest{GenerationID: "new", OperationID: "validated-live-apply", Now: now}

	for range 2 {
		if err := m.PromoteLive(request); err != nil {
			t.Fatal(err)
		}
	}

	if efi.entries.Default != "katl-new.conf" {
		t.Fatalf("firmware default = %q, want katl-new.conf", efi.entries.Default)
	}
	selection := selectionOf(t, root)
	if selection.DefaultGenerationID != "new" || selection.PreviousKnownGoodGenerationID != "old" || selection.BootedGenerationID != "old" || selection.Revision != 1 {
		t.Fatalf("selection = %+v, want one promotion of new over old", selection)
	}
	transitions := 0
	for _, transition := range statusOf(t, root, "new").StatusTransitions {
		if transition.OperationID == request.OperationID {
			transitions++
		}
	}
	if transitions != 1 {
		t.Fatalf("operation %s recorded %d transitions, want 1", request.OperationID, transitions)
	}
}
