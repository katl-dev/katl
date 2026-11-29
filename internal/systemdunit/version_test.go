package systemdunit

import (
	"cmp"
	"testing"
)

func TestVersionOrder(t *testing.T) {
	// Ordered corpus and equivalent spellings from systemd's
	// src/test/test-string-util.c, TEST(strverscmp_improved).
	versions := []string{
		"~1", "", "ab", "abb", "abc", "0001", "002", "12", "122", "122.9",
		"123~rc1", "123", "123-a", "123-a.1", "123-a1", "123-a1.1",
		"123-3", "123-3.1", "123^patch1", "123^1", "123.a-1", "123.1-1",
		"123a-1", "124",
	}
	for i, left := range versions {
		for j, right := range versions {
			if got := CompareVersions(left, right); got != cmp.Compare(i, j) {
				t.Errorf("CompareVersions(%q, %q) = %d, want %d", left, right, got, cmp.Compare(i, j))
			}
		}
	}
	for _, pair := range [][2]string{
		{"123_aa2-67.89", "123aa+2-67.89"},
		{"123", "00123"},
		{"a+", "_a"},
		{"123.0045", "123.45"},
	} {
		if got := CompareVersions(pair[0], pair[1]); got != 0 {
			t.Errorf("CompareVersions(%q, %q) = %d, want equal", pair[0], pair[1], got)
		}
	}
}
