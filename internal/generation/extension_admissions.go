package generation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const extensionAdmissionsFile = "extension-admissions.json"

func ReadExtensionAdmissions(root, generationID string) (extensionprovenance.Records, error) {
	dir, err := GenerationDir(root, generationID)
	if err != nil {
		return extensionprovenance.Records{}, err
	}
	return readExtensionAdmissions(filepath.Join(dir, extensionAdmissionsFile))
}

func readExtensionAdmissions(path string) (extensionprovenance.Records, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return extensionprovenance.Records{}, err
	}
	envelope, err := decodeVersionedEnvelope(data, ExtensionAdmissionsRecordType)
	if err != nil {
		return extensionprovenance.Records{}, err
	}
	return extensionprovenance.DecodeRecords(envelope.Payload, extensionrelease.ValidateRepository)
}

// writeExtensionAdmissions runs under the generation state lock before the
// spec is published. A retry must use the same attachment.
func writeExtensionAdmissions(dir string, admissions []extensionprovenance.Record, specExists bool) error {
	path := filepath.Join(dir, extensionAdmissionsFile)
	records := extensionprovenance.NewRecords(admissions)
	previous, err := readExtensionAdmissions(path)
	if err == nil {
		if !reflect.DeepEqual(previous, records) {
			return fmt.Errorf("generation extension admissions are immutable")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read generation extension admissions: %w", err)
	}
	if len(admissions) == 0 {
		return nil
	}
	if specExists {
		return fmt.Errorf("cannot attach extension admissions to a published generation")
	}
	if err := records.Validate(extensionrelease.ValidateRepository); err != nil {
		return fmt.Errorf("generation extension admissions: %w", err)
	}
	data, err := marshalRecordEnvelope(ExtensionAdmissionsRecordType, records)
	if err != nil {
		return err
	}
	return persistedrecord.WriteFileAtomic(path, data, 0o644)
}
