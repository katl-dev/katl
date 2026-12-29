package efiboot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetLoaderDefaultKeepsOtherSettings(t *testing.T) {
	for _, tt := range []struct {
		name, config, want string
	}{
		{name: "no file", want: "default katl-7.conf\n"},
		{
			name:   "replaces defaults",
			config: "#default old-*\ntimeout 3\ndefault old-*\n  default\tkatl-6.conf\nconsole-mode keep\n",
			want:   "#default old-*\ntimeout 3\nconsole-mode keep\ndefault katl-7.conf\n",
		},
		{name: "unterminated line", config: "timeout 3", want: "timeout 3\ndefault katl-7.conf\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "efi/loader/loader.conf")
			if tt.config != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tt.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			if err := SetLoaderDefault(root, "loader/entries/katl-7.conf"); err != nil {
				t.Fatal(err)
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("loader.conf = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSetLoaderDefaultReplacesUnreadableFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "efi/loader/loader.conf")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// A link to itself fails every read, for root too.
	if err := os.Symlink("loader.conf", path); err != nil {
		t.Fatal(err)
	}

	if err := SetLoaderDefault(root, "loader/entries/katl-7.conf"); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "default katl-7.conf\n" {
		t.Fatalf("loader.conf = %q", got)
	}
}
