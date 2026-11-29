package systemdtext

import (
	"slices"
	"testing"
)

func TestLines(t *testing.T) {
	tests := []struct {
		name, text string
		want       []string
	}{
		{"empty", "", nil},
		{"unterminated", "a", []string{"a"}},
		{"line feed", "a\nb\n", []string{"a", "b"}},
		{"lone carriage return", "#x\rID=_any\n", []string{"#x", "ID=_any"}},
		{"carriage return line feed", "a\r\nb\r\n", []string{"a", "b"}},
		{"mixed", "a\rb\nc\r\nd", []string{"a", "b", "c", "d"}},
		{"blank lines", "a\n\nb\r\rc", []string{"a", "", "b", "", "c"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := slices.Collect(Lines(test.text)); !slices.Equal(got, test.want) {
				t.Fatalf("Lines(%q) = %q, want %q", test.text, got, test.want)
			}
		})
	}

	t.Run("stops when the caller stops", func(t *testing.T) {
		seen := 0
		for range Lines("a\nb\nc") {
			seen++
			break
		}
		if seen != 1 {
			t.Fatalf("saw %d lines after break", seen)
		}
	})
}
