package systemdunit

import (
	"cmp"
	"strings"
)

// CompareVersions implements the ordering of systemd's strverscmp_improved.
// ADR-020, Confext ordering, uses this order for extension image names.
func CompareVersions(a, b string) int {
	a, _, _ = strings.Cut(a, "\x00")
	b, _, _ = strings.Cut(b, "\x00")
	for {
		a = strings.TrimLeftFunc(a, invalidVersionChar)
		b = strings.TrimLeftFunc(b, invalidVersionChar)
		for _, mark := range []byte{'~', 0, '-', '^', '.'} {
			left, right := atVersionMark(a, mark), atVersionMark(b, mark)
			if left != right {
				if left {
					return -1
				}
				return 1
			}
			if left {
				if mark == 0 {
					return 0
				}
				a, b = a[1:], b[1:]
			}
		}
		// A shared separator can consume the last byte of either string.
		digits := atVersionDigit(a) || atVersionDigit(b)
		left, right := versionRun(a, digits), versionRun(b, digits)
		a, b = a[len(left):], b[len(right):]
		if digits {
			if left == "" || right == "" {
				return cmp.Compare(len(left), len(right))
			}
			left, right = strings.TrimLeft(left, "0"), strings.TrimLeft(right, "0")
			if order := cmp.Compare(len(left), len(right)); order != 0 {
				return order
			}
		}
		if order := strings.Compare(left, right); order != 0 {
			return order
		}
	}
}

func invalidVersionChar(c rune) bool {
	return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
		c == '~' || c == '-' || c == '^' || c == '.')
}

func atVersionMark(s string, mark byte) bool {
	if len(s) == 0 {
		return mark == 0
	}
	return s[0] == mark
}

func atVersionDigit(s string) bool {
	return len(s) > 0 && s[0] >= '0' && s[0] <= '9'
}

func versionRun(s string, digits bool) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if digits {
			if c < '0' || c > '9' {
				return s[:i]
			}
		} else if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return s[:i]
		}
	}
	return s
}
