package extensionprovenance

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

// The wire structs have required, case-sensitive fields. Only fields tagged
// omitempty may be absent. Check keys as they are read so duplicate keys and
// null values cannot silently replace signed or persisted data.
func decode[T any](data []byte) (T, error) {
	var value T
	if !utf8.Valid(data) {
		return value, errors.New("expected UTF-8 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decodeValue(decoder, reflect.ValueOf(&value).Elem()); err != nil {
		return value, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return value, errors.New("unexpected data after JSON value")
	}
	return value, nil
}

func decodeValue(decoder *json.Decoder, value reflect.Value) error {
	switch value.Kind() {
	case reflect.Struct:
		return decodeObject(decoder, value)
	case reflect.Slice:
		if value.Type().Elem().Kind() != reflect.Uint8 {
			if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
				return errors.New("expected JSON array")
			}
			value.Set(reflect.MakeSlice(value.Type(), 0, 0))
			for decoder.More() {
				element := reflect.New(value.Type().Elem()).Elem()
				if err := decodeValue(decoder, element); err != nil {
					return fmt.Errorf("element %d: %w", value.Len(), err)
				}
				value.Set(reflect.Append(value, element))
			}
			_, err := decoder.Token()
			return err
		}
	}

	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("null is not allowed")
	}
	if value.Kind() == reflect.Slice {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return errors.New("expected base64 JSON string")
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || base64.StdEncoding.EncodeToString(decoded) != encoded {
			return errors.New("expected canonical base64")
		}
		value.SetBytes(decoded)
		return nil
	}
	return json.Unmarshal(raw, value.Addr().Interface())
}

func decodeObject(decoder *json.Decoder, value reflect.Value) error {
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errors.New("expected JSON object")
	}
	typ := value.Type()
	fields := make(map[string]int, typ.NumField())
	seen := make([]bool, typ.NumField())
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		fields[name] = i
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		i, ok := fields[name]
		if !ok {
			return fmt.Errorf("unknown field %q", name)
		}
		if seen[i] {
			return fmt.Errorf("duplicate field %q", name)
		}
		seen[i] = true
		if err := decodeValue(decoder, value.Field(i)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	for i, present := range seen {
		name, option, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if !present && option != "omitempty" {
			return fmt.Errorf("missing field %q", name)
		}
	}
	return nil
}
