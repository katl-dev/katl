package targetfacts

import (
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const baseRuntimesRoot = "../../mkosi.profiles/runtime/mkosi.extra"

func TestContainerdRuntimePlugin(t *testing.T) {
	plugin, err := ContainerdRuntimePlugin(os.DirFS(baseRuntimesRoot))
	if err != nil || plugin != "io.containerd.cri.v1.runtime" {
		t.Fatalf("base plugin = %q, %v", plugin, err)
	}

	for _, test := range []struct {
		name, config, want, wantErr string
	}{
		{"older plugin", "version = 2\n[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.runc]\n", "io.containerd.grpc.v1.cri", ""},
		{"no handlers", "version = 3\n[plugins.'io.containerd.cri.v1.runtime'.cni]\nconf_dir = 'x'\n", "", ""},
		{"two plugins", "version = 3\n[plugins.a.containerd.runtimes.x]\n[plugins.b.containerd.runtimes.y]\n", "", "several plugins"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fstest.MapFS{containerdConfigPath: {Data: []byte(test.config)}}
			got, err := ContainerdRuntimePlugin(root)
			if got != test.want || (err == nil) != (test.wantErr == "") || err != nil && !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("ContainerdRuntimePlugin() = %q, %v; want %q, %q", got, err, test.want, test.wantErr)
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
