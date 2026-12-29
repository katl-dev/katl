// Package recoverykey creates the recovery keys of encrypted volumes and keeps
// them on the operator's workstation.
package recoverykey

import (
	"crypto/rand"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// The systemd recovery key format: 256 bits in modhex, as eight groups of eight
// characters. See systemd-cryptenroll(1), --recovery-key.
const (
	keyBytes = 32
	modhex   = "cbdefghijklnrtuv"
	redacted = "[redacted]"
	// StateVolume names the state volume of a node in a set of its keys.
	StateVolume = "state"
)

var keyFormat = regexp.MustCompile(`^[` + modhex + `]{8}(-[` + modhex + `]{8}){7}$`)

// Key is a volume's recovery key. Formatting and encoding it never shows the
// secret; only Secret does.
type Key struct {
	// A pointer, so that fmt prints an address for a Key held in an unexported
	// field, where it cannot call Format.
	secret *string
}

// Parse accepts a key in the systemd recovery key format.
func Parse(value string) (Key, error) {
	if !keyFormat.MatchString(value) {
		return Key{}, fmt.Errorf("recovery key must be eight groups of eight modhex characters separated by '-'")
	}
	return Key{secret: &value}, nil
}

func generate(random io.Reader) (Key, error) {
	var raw [keyBytes]byte
	if _, err := io.ReadFull(random, raw[:]); err != nil {
		return Key{}, fmt.Errorf("generate recovery key: %w", err)
	}
	var encoded strings.Builder
	for i, b := range raw {
		if i > 0 && i%4 == 0 {
			encoded.WriteByte('-')
		}
		encoded.WriteByte(modhex[b>>4])
		encoded.WriteByte(modhex[b&0x0f])
	}
	return Parse(encoded.String())
}

func newKey() (Key, error) { return generate(rand.Reader) }

// Secret returns the key as the passphrase that unlocks the volume, without a
// trailing newline. It is empty for the zero Key.
func (k Key) Secret() []byte {
	if k.secret == nil {
		return nil
	}
	return []byte(*k.secret)
}

// Equal reports whether both hold the same secret.
func (k Key) Equal(other Key) bool { return string(k.Secret()) == string(other.Secret()) }

func (k Key) String() string   { return redacted }
func (k Key) GoString() string { return redacted }

// Format redacts every verb, including the ones that skip String.
func (k Key) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, redacted) }

func (k Key) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
