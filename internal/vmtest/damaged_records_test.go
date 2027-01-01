package vmtest

import (
	"encoding/json"
)

// requireDamagedRecordsRefused strips the extension records from the node's
// current generation and requires cluster apply to refuse it before staging,
// then requires the same change to apply once the generation is what a writer
// without extension records leaves behind.
func (b *activationFailureBoot) requireDamagedRecordsRefused(clusterConfig string) {
	b.t.Helper()
	directory := "/var/lib/katl/generations/" + b.generation
	b.guestShell("strip-extension-records", "rm "+directory+"/extensions.json")
	apply := []string{"cluster", "apply", "--config", clusterConfig, "--node", b.node.Name}
	before := b.generationState()
	for name, args := range map[string][]string{
		"damaged-records-plan":  append(apply[:len(apply):len(apply)], "--plan"),
		"damaged-records-apply": apply,
	} {
		_, err := runKatlctlOutcome(b.t, b.ctx, b.result, b.katlctl, name, args...)
		if err == nil || !containsAll(err.Error(), "generation "+b.generation, "records are damaged", "katlctl node generations list "+b.node.Name) {
			b.t.Fatalf("%s error = %v, want a refusal that names generation %s and what to run next", name, err, b.generation)
		}
	}
	if got := b.generationState(); got != before {
		b.t.Fatalf("refused apply changed generation state from\n%s\nto\n%s", before, got)
	}

	// Without writtenBy, a missing attachment is what an older writer leaves.
	specPath := directory + "/spec.json"
	var spec map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readGuestFile(b.t, b.ctx, b.guest, specPath)), &spec); err != nil {
		b.t.Fatalf("decode %s: %v", specPath, err)
	}
	if _, ok := spec["writtenBy"]; !ok {
		b.t.Fatalf("%s states no writer, so the refusal above did not come from a lost attachment", specPath)
	}
	delete(spec, "writtenBy")
	unwritten, err := json.Marshal(spec)
	if err != nil {
		b.t.Fatal(err)
	}
	writeGuestFile(b.t, b.ctx, b.guest, specPath, unwritten, 0o644)
	runKatlctl(b.t, b.ctx, b.result, b.katlctl, "unrecorded-generation-apply", apply...)
	if got := bootSelectionFromGuest(b.t, b.ctx, b.guest).DefaultGenerationID; got == b.generation {
		b.t.Fatalf("apply left %s as the default, want a new generation derived from it", got)
	}
}
