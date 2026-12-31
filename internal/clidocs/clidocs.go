// Package clidocs checks that the command lines in the user documentation
// name commands and flags that a tool offers. It is for tests.
package clidocs

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// Check reports every line of README.md and of the documents under docs,
// except docs/internal, that runs root with a command or long flag it does not
// have. repo is the repository root.
func Check(t *testing.T, repo string, root *cobra.Command) {
	t.Helper()
	paths := []string{filepath.Join(repo, "README.md")}
	if err := filepath.WalkDir(filepath.Join(repo, "docs"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path == filepath.Join(repo, "docs", "internal") {
			return filepath.SkipDir
		}
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(path), ".md") {
			paths = append(paths, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	root.InitDefaultCompletionCmd()
	for _, path := range paths {
		content, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(content)
		lineNumber := 0
		for scanner.Scan() {
			lineNumber++
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, root.Name()+" ") {
				continue
			}
			startLine := lineNumber
			invocation := strings.TrimSuffix(line, "\\")
			for strings.HasSuffix(line, "\\") && scanner.Scan() {
				lineNumber++
				line = strings.TrimSpace(scanner.Text())
				invocation += " " + strings.TrimSuffix(line, "\\")
			}
			checkInvocation(t, root, path, startLine, invocation)
		}
		if err := scanner.Err(); err != nil {
			t.Errorf("scan %s: %v", path, err)
		}
		content.Close()
	}
}

func checkInvocation(t *testing.T, root *cobra.Command, path string, line int, invocation string) {
	t.Helper()
	fields := strings.Fields(invocation)
	if len(fields) < 2 {
		return
	}
	command, remaining, err := root.Find(fields[1:])
	if err != nil {
		t.Errorf("%s:%d documents an unknown command in %q: %v", path, line, invocation, err)
		return
	}
	if command.HasSubCommands() && len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
		t.Errorf("%s:%d documents unknown %s subcommand %q", path, line, command.CommandPath(), remaining[0])
		return
	}
	for _, field := range remaining {
		if !strings.HasPrefix(field, "--") {
			continue
		}
		name := strings.TrimPrefix(strings.SplitN(field, "=", 2)[0], "--")
		if command.Flags().Lookup(name) == nil && command.InheritedFlags().Lookup(name) == nil {
			t.Errorf("%s:%d documents unknown %s flag --%s", path, line, command.CommandPath(), name)
		}
	}
}
