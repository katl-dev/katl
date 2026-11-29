package queueadmission

import "strings"

// stackFooter starts the advertisement gh stack appends to a pull request
// body.
const stackFooter = `<sub>Stack created with <a href="https://github.com/github/gh-stack`

// StripStackFooter removes the footer gh stack adds to a pull request body,
// with the rule and blank lines around it, so that the squash commit ends with
// the author's text and trailers. A body without a footer is returned as it
// is, and so is a footer quoted in a code fence.
func StripStackFooter(body string) string {
	lines := strings.Split(body, "\n")
	footers := map[int]bool{}
	for i, line := range unfencedLines(lines) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, stackFooter) && strings.HasSuffix(line, "</sub>") {
			footers[i] = true
		}
	}
	if len(footers) == 0 {
		return body
	}

	blank := func(line string) bool { return strings.TrimSpace(line) == "" }
	trimEnd := func(lines []string) []string {
		for len(lines) > 0 && blank(lines[len(lines)-1]) {
			lines = lines[:len(lines)-1]
		}
		return lines
	}
	var kept []string
	// gap is set after a footer until the next line of the author's text.
	gap := false
	for i, line := range lines {
		switch {
		case footers[i]:
			kept = trimEnd(kept)
			if len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "---" {
				kept = trimEnd(kept[:len(kept)-1])
			}
			gap = true
		case gap && blank(line):
		default:
			if gap && len(kept) > 0 {
				kept = append(kept, "")
			}
			gap = false
			kept = append(kept, line)
		}
	}
	return strings.TrimSuffix(strings.Join(kept, "\n"), "\r")
}
