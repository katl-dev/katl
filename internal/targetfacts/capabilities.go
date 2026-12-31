package targetfacts

import (
	"encoding/json"
	"fmt"
)

// NodeCapabilities is the kind of the capabilities a node's state and
// configuration can need of the runtime it boots.
const NodeCapabilities = "node"

// Node capability names. They follow ADR-020's requirement token grammar, and a
// name is never given another meaning.
const (
	// ExtensionRecordsV2Capability says the runtime reads a generation's
	// extension attachment at recordVersion 2.
	ExtensionRecordsV2Capability = "extension-records-v2"
	SharedKubeletBaseCapability  = "shared-kubelet-base-v1"
	StorageEncryptionCapability  = "storage-encryption-v1"
)

// Capabilities is what a release declares its runtime can do, as names grouped
// by kind. A reader ignores kinds and names it does not know, so adding one
// does not change the schema version.
type Capabilities map[string][]string

// DeclaredCapabilities is what the runtime built from this source declares.
func DeclaredCapabilities() Capabilities {
	return Capabilities{NodeCapabilities: {ExtensionRecordsV2Capability, SharedKubeletBaseCapability, StorageEncryptionCapability}}
}

// Declaration is the stable envelope of the facts. Its fields keep their names
// and types in every schema version, so a program reads them from the facts of
// any release, older or newer than itself.
type Declaration struct {
	SchemaVersion int          `json:"schemaVersion"`
	Capabilities  Capabilities `json:"capabilities"`
}

// DecodeDeclaration reads the stable envelope of one facts document.
func DecodeDeclaration(data []byte) (Declaration, error) {
	var declaration Declaration
	if err := json.Unmarshal(data, &declaration); err != nil {
		return Declaration{}, fmt.Errorf("decode target facts: %w", err)
	}
	if declaration.SchemaVersion < 1 {
		return Declaration{}, fmt.Errorf("target facts: unsupported schema version %d", declaration.SchemaVersion)
	}
	return declaration, nil
}
