// Package consoletest reads rendered operator console dashboards for tests.
package consoletest

import "strings"

// divider separates the Node and Kubernetes panes of a split dashboard.
const divider = "│"

// Contains reports whether every want appears in the rendered dashboard once
// wrapping, indentation and the pane divider are ignored. A split dashboard
// writes its panes side by side, so text that wraps inside one pane is
// interleaved with the other pane's rows; each pane is therefore also read
// as one stream of its own.
func Contains(rendered string, wants ...string) bool {
	var left, right strings.Builder
	for line := range strings.SplitSeq(rendered, "\n") {
		before, after, split := strings.Cut(line, divider)
		if !split {
			before, after = line, line
		}
		left.WriteString(before + "\n")
		right.WriteString(after + "\n")
	}
	readings := [...]string{compact(rendered), compact(left.String()), compact(right.String())}

	for _, want := range wants {
		want = compact(want)
		found := false
		for _, reading := range readings {
			if strings.Contains(reading, want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func compact(text string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(text, divider, "")), "")
}
