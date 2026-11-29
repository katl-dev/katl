package targetfacts

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const baseRuntimesRoot = "../../mkosi.profiles/runtime/mkosi.extra"

func TestContainerdBaseRuntimes(t *testing.T) {
	config := func(data string) fs.FS {
		return fstest.MapFS{containerdConfigPath: {Data: []byte(data)}}
	}
	// Declared in reverse order, so that unsorted names cannot pass.
	const several = `version = 3
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kata]
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.crun]
`
	for _, test := range []struct {
		name         string
		root         fs.FS
		wantPlugin   string
		wantHandlers []string
		wantErr      string
	}{
		{"shipped base", os.DirFS(baseRuntimesRoot), "io.containerd.cri.v1.runtime", []string{"crun"}, ""},
		{"several handlers", config(several), "io.containerd.cri.v1.runtime", []string{"crun", "kata", "runsc"}, ""},
		{"older plugin", config("version = 2\n[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.runc]\n"), "io.containerd.grpc.v1.cri", []string{"runc"}, ""},
		{"no handlers", config("version = 3\n[plugins.'io.containerd.cri.v1.runtime'.cni]\nconf_dir = 'x'\n"), "", nil, ""},
		{"two plugins", config("version = 3\n[plugins.a.containerd.runtimes.x]\n[plugins.b.containerd.runtimes.y]\n"), "", nil, "several plugins"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plugin, handlers, err := ContainerdBaseRuntimes(test.root)
			if plugin != test.wantPlugin || !slices.Equal(handlers, test.wantHandlers) || (err == nil) != (test.wantErr == "") || err != nil && !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("ContainerdBaseRuntimes() = %q, %q, %v; want %q, %q, %q", plugin, handlers, err, test.wantPlugin, test.wantHandlers, test.wantErr)
			}
		})
	}
}

func TestContainerdRuntimeHandlers(t *testing.T) {
	const plugin = "io.containerd.cri.v1.runtime"
	const table = "plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.<name>"
	for _, test := range []struct {
		name, config string
		plugin       string
		want         []string
		wantErr      string
	}{
		{"handler and options", "version = 3\n[plugins.'" + plugin + "'.containerd.runtimes.runsc]\nruntime_type = 'x'\n[plugins.'" + plugin + "'.containerd.runtimes.runsc.options]\nTypeUrl = 'y'\n", plugin, []string{"runsc"}, ""},
		{"two handlers", "version = 3\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n[plugins.'" + plugin + "'.containerd.runtimes.b]\n", plugin, []string{"a", "b"}, ""},
		{"top-level runtimes", "version = 3\n[runtimes.runsc]\n", plugin, nil, table},
		{"another plugin", "version = 3\n[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.runsc]\n", plugin, nil, table},
		{"other plugin table", "version = 3\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n[plugins.'io.containerd.internal.v1.opt']\npath = '/x'\n", plugin, nil, table},
		{"other containerd field", "version = 3\n[plugins.'" + plugin + "'.containerd]\ndefault_runtime_name = 'a'\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n", plugin, nil, table},
		{"other plugin field", "version = 3\n[plugins.'" + plugin + "'.cni]\nconf_dir = 'x'\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n", plugin, nil, table},
		{"no handlers", "version = 3\n[plugins.'" + plugin + "'.containerd.runtimes]\n", plugin, nil, table},
		{"handler is a value", "version = 3\n[plugins.'" + plugin + "'.containerd]\nruntimes = { a = 1 }\n", plugin, nil, "must be a table"},
		{"imports", "version = 3\nimports = ['/x']\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n", plugin, nil, "imports"},
		{"unnamed plugin", "version = 3\n[plugins.'" + plugin + "'.containerd.runtimes.a]\n", "", nil, "no CRI runtime plugin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, _, err := DecodeContainerdConfig([]byte(test.config))
			if err != nil {
				t.Fatal(err)
			}
			handlers, err := ContainerdRuntimeHandlers(config, test.plugin)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("ContainerdRuntimeHandlers() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			var names []string
			for name := range handlers {
				names = append(names, name)
			}
			slices.Sort(names)
			if err != nil || !slices.Equal(names, test.want) {
				t.Fatalf("ContainerdRuntimeHandlers() = %v, %v; want %v", names, err, test.want)
			}
		})
	}
}
