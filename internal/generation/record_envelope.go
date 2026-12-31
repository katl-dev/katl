package generation

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	GenerationSpecRecordType    = "katl.generation.spec"
	GenerationStatusRecordType  = "katl.generation.status"
	ConfigApplyStatusRecordType = "katl.generation.config-apply-status"
	BootSelectionRecordType     = "katl.boot.selection"
	VolumeBindingsRecordType    = "katl.volume.retired-bindings"
	persistedRecordVersion      = 1
)

func marshalRecordEnvelope(recordType string, payload any) ([]byte, error) {
	return marshalWrittenRecordEnvelope(recordType, payload, nil)
}

// marshalWrittenRecordEnvelope encodes a record that states the writer.
func marshalWrittenRecordEnvelope(recordType string, payload any, writer *persistedrecord.Writer) ([]byte, error) {
	return marshalVersionedRecordEnvelope(recordType, persistedRecordVersion, payload, writer)
}

func marshalVersionedRecordEnvelope(recordType string, version int, payload any, writer *persistedrecord.Writer) ([]byte, error) {
	payloadData, err := MarshalCanonicalJSON(payload)
	if err != nil {
		return nil, err
	}
	return persistedrecord.MarshalEnvelope(persistedrecord.Envelope{
		RecordType:    recordType,
		RecordVersion: version,
		WrittenBy:     writer,
		Payload:       payloadData,
	})
}

func decodeRecordEnvelope[T any](data []byte, recordType string) (T, bool, error) {
	payload, _, ok, err := decodeWrittenRecordEnvelope[T](data, recordType)
	return payload, ok, err
}

// decodeWrittenRecordEnvelope also returns the writer the envelope states.
// laterVersions are the schemas after persistedRecordVersion that the caller
// reads.
func decodeWrittenRecordEnvelope[T any](data []byte, recordType string, laterVersions ...int) (T, *persistedrecord.Writer, bool, error) {
	var zero T
	if !looksLikeRecordEnvelope(data) {
		return zero, nil, false, nil
	}
	envelope, err := decodeVersionedEnvelope(data, recordType, laterVersions...)
	if err != nil {
		return zero, nil, true, err
	}
	payload, err := persistedrecord.DecodePayload[T](envelope)
	if err != nil {
		return zero, nil, true, err
	}
	return payload, envelope.WrittenBy, true, nil
}

func decodeVersionedEnvelope(data []byte, recordType string, laterVersions ...int) (persistedrecord.Envelope, error) {
	envelope, err := persistedrecord.DecodeEnvelope(data)
	if err != nil {
		return envelope, err
	}
	if envelope.RecordType != recordType {
		return envelope, fmt.Errorf("%w: got %s/v%d, want %s/v%d", persistedrecord.ErrUnsupportedRecord, envelope.RecordType, envelope.RecordVersion, recordType, persistedRecordVersion)
	}
	if envelope.RecordVersion != persistedRecordVersion && !slices.Contains(laterVersions, envelope.RecordVersion) {
		return envelope, fmt.Errorf("%w: %s/v%d", persistedrecord.ErrUnsupportedRecord, envelope.RecordType, envelope.RecordVersion)
	}
	return envelope, nil
}

func looksLikeRecordEnvelope(data []byte) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return false
	}
	if _, ok := fields["recordType"]; ok {
		return true
	}
	if _, ok := fields["recordVersion"]; ok {
		return true
	}
	if _, ok := fields["payload"]; ok {
		return true
	}
	return false
}
