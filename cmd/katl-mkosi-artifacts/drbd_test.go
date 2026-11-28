package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKernelBuildDirectory(t *testing.T) {
	repo := t.TempDir()
	directory := t.TempDir()
	cfg, err := configFromEnv(map[string]string{"KATL_MKOSI_BUILD_DIR": directory}, repo)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeRoot != filepath.Join(directory, "katl-runtime-root.squashfs") || cfg.RuntimeUKI != filepath.Join(directory, "katl-runtime.efi") {
		t.Fatalf("runtime input paths did not honor the build directory: %s, %s", cfg.RuntimeRoot, cfg.RuntimeUKI)
	}
}

func TestPreparedKernelInputs(t *testing.T) {
	for _, test := range []struct {
		name    string
		release string
		missing string
	}{
		{
			name:    "matching inputs",
			release: "6.12.1-katl",
		},
		{
			name:    "different kernel",
			release: "6.12.2-katl",
		},
		{
			name:    "missing symbol versions",
			release: "6.12.1-katl",
			missing: "Module.symvers",
		},
		{
			name:    "unprepared headers",
			release: "6.12.1-katl",
			missing: "include/generated/autoconf.h",
		},
		{
			name:    "missing configuration",
			release: "6.12.1-katl",
			missing: ".config",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			for path, content := range map[string]string{
				"include/config/kernel.release": "6.12.1-katl\n",
				"include/generated/autoconf.h":  "#define CONFIG_MODVERSIONS 1\n",
				"Module.symvers":                "0x12345678\tmodule_layout\tvmlinux\tEXPORT_SYMBOL\n",
				".config":                       "CONFIG_MODVERSIONS=y\n",
			} {
				if path == test.missing {
					content = ""
				}
				full := filepath.Join(directory, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := validateKernelInputs(directory, test.release)
			valid := test.missing == "" && test.release == "6.12.1-katl"
			if (err == nil) != valid {
				t.Fatalf("validate inputs = %v, valid = %t", err, valid)
			}
		})
	}
}
