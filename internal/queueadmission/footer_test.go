package queueadmission

import "testing"

func TestStripStackFooter(t *testing.T) {
	// The footer as gh stack writes it.
	const footer = `<sub>Stack created with <a href="https://github.com/github/gh-stack">GitHub Stacks CLI</a> • <a href="https://gh.io/stacks-feedback">Give Feedback 💬</a></sub>`
	const appended = "\n\n---\n\n" + footer

	for _, tc := range []struct {
		name string
		body string
		want string
		// kept marks a body that must come back unchanged.
		kept bool
	}{
		{name: "after a body", body: "Layer 1 of stack s4." + appended, want: "Layer 1 of stack s4."},
		{name: "as the whole body", body: footer, want: ""},
		{name: "after a trailer", body: "Change.\n\nRelease-Note: skip" + appended + "\n", want: "Change.\n\nRelease-Note: skip"},
		{name: "before a trailer added later", body: "Change." + appended + "\n\nRelease-Note: skip", want: "Change.\n\nRelease-Note: skip"},
		{name: "with CRLF line ends", body: "Change.\r\n\r\n---\r\n\r\n" + footer + "\r\n", want: "Change."},
		{name: "with other link text",
			body: "Change.\n\n<sub>Stack created with <a href=\"https://github.com/github/gh-stack/\">gh stack</a></sub>",
			want: "Change."},
		{name: "without a footer", body: "Change.\n\n---\n\nMore.\n", kept: true},
		{name: "with the author's own link",
			body: "Uses [gh stack](https://github.com/github/gh-stack).\n\n<sub>See <a href=\"https://github.com/github/gh-stack\">gh stack</a></sub>", kept: true},
		{name: "with the footer mentioned in a sentence", body: "GitHub appends `" + footer + "` to bodies.", kept: true},
		{name: "with the footer quoted in a fence", body: "It appends:\n\n```\n" + footer + "\n```\n", kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if tc.kept {
				want = tc.body
			}

			got := StripStackFooter(tc.body)
			if got != want {
				t.Errorf("StripStackFooter(%q) = %q, want %q", tc.body, got, want)
			}
			if again := StripStackFooter(got); again != got {
				t.Errorf("a second strip changed %q to %q", got, again)
			}
		})
	}
}
