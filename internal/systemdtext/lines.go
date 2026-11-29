// Package systemdtext reads text files the way systemd does.
package systemdtext

import (
	"iter"
	"strings"
)

// Lines splits text at LF, CR and CRLF, as systemd's read_line does for unit
// files and for the env files it reads release records from. A line that a
// stricter reader would take for part of a comment can be a directive to
// systemd, so every parser of such files must split lines through this
// function.
func Lines(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for len(text) > 0 {
			end := strings.IndexAny(text, "\r\n")
			if end < 0 {
				yield(text)
				return
			}
			line, terminator := text[:end], text[end]
			text = text[end+1:]
			if terminator == '\r' && strings.HasPrefix(text, "\n") {
				text = text[1:]
			}
			if !yield(line) {
				return
			}
		}
	}
}
