package recoverykey

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// The expected key follows systemd's recovery key encoding: each byte is two
// modhex characters, high nibble first, with a dash after every four bytes.
func TestGenerateUsesTheSystemdRecoveryKeyFormat(t *testing.T) {
	random := bytes.Repeat([]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}, 4)
	key, err := generate(bytes.NewReader(random))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSuffix(strings.Repeat("cbdefghi-jklnrtuv-", 4), "-")
	if got := string(key.Secret()); got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}

	if _, err := generate(bytes.NewReader(random[:31])); err == nil {
		t.Fatal("generate() accepted less than 256 bits of randomness")
	}
}

func TestKeyNeverShowsItsSecret(t *testing.T) {
	const secret = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"
	key, err := Parse(secret)
	if err != nil {
		t.Fatal(err)
	}
	type holder struct{ key Key }
	entry := Entry{Key: key}

	var shown bytes.Buffer
	for _, value := range []any{key, &key, entry, &entry, []Key{key}, holder{key}, &holder{key}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			fmt.Fprintf(&shown, verb+"\n", value)
		}
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		shown.Write(data)
		slog.New(slog.NewTextHandler(&shown, nil)).Info("key", "value", value)
		slog.New(slog.NewJSONHandler(&shown, nil)).Info("key", "value", value)
	}
	shown.WriteString(key.String() + key.GoString())

	for _, leak := range []string{"cbdefghi", "6362646566", "99 98 100"} {
		if strings.Contains(shown.String(), leak) {
			t.Fatalf("output shows the key (%q):\n%s", leak, shown.String())
		}
	}
}
