package kubernetesrelease

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/glibcabi/elftest"
)

const fixtureInterpreter = "/lib64/ld-linux-x86-64.so.2"

func TestRuntimeCheck(t *testing.T) {
	socat := func(needed string, imports ...elftest.Symbol) string {
		return string(elftest.Build(elftest.Object{
			Interpreter: fixtureInterpreter, Needed: []string{needed}, Imports: imports,
		}))
	}
	tests := map[string]struct {
		change    func(payload, root *fixtureTree)
		published bool
		want      []string
	}{
		"works": {},
		"a missing library": {
			change: func(payload, _ *fixtureTree) { payload.file("usr/bin/socat", socat("libssl.so.3")) },
			want:   []string{"/usr/bin/socat: needs libssl.so.3, which is not in the payload or the root (KatlOS 2027.1.1)"},
		},
		"a library without the imported version": {
			change: func(payload, _ *fixtureTree) {
				payload.file("usr/bin/socat", socat("libssl.so.4", elftest.Symbol{Library: "libssl.so.4", Name: "SSL_new", Version: "OPENSSL_4.1"}))
			},
			want: []string{
				"/usr/bin/socat: libssl.so.4 does not define version OPENSSL_4.1 (KatlOS 2027.1.1)",
				"/usr/bin/socat: libssl.so.4 does not define SSL_new@OPENSSL_4.1 (KatlOS 2027.1.1)",
			},
		},
		"a library without the imported symbol": {
			change: func(payload, _ *fixtureTree) {
				payload.file("usr/bin/socat", socat("libssl.so.4", elftest.Symbol{Library: "libssl.so.4", Name: "SSL_gone", Version: "OPENSSL_4.0"}))
			},
			want: []string{"/usr/bin/socat: libssl.so.4 does not define SSL_gone@OPENSSL_4.0 (KatlOS 2027.1.1)"},
		},
		// glibc keeps the version in the library that used to define a symbol and
		// defines the symbol in libc.
		"a symbol that moved to a library that library needs": {
			change: func(payload, _ *fixtureTree) {
				payload.file("usr/bin/socat", socat("libpthread.so.0", elftest.Symbol{Library: "libpthread.so.0", Name: "pthread_create", Version: "GLIBC_2.2.5"}))
			},
		},
		"a library that the payload carries": {
			change: func(payload, _ *fixtureTree) {
				payload.file("usr/bin/socat", socat("libssl.so.3"))
				payload.file("usr/lib64/libssl.so.3", string(elftest.Build(elftest.Object{})))
			},
			want: []string{
				"/usr/lib64: is not a path a Kubernetes payload may hold",
				"/usr/lib64/libssl.so.3: is not a path a Kubernetes payload may hold (KatlOS 2027.1.1)"},
		},
		"a program that only the root has": {
			change: func(payload, root *fixtureTree) {
				payload.remove("usr/bin/kubelet")
				root.file("usr/bin/kubelet", "base")
			},
			want: []string{"/usr/bin/kubelet: is missing from the payload (KatlOS 2027.1.1)"},
		},
		"a program that links to the mounted payload": {
			change: func(payload, _ *fixtureTree) { payload.link("usr/bin/kubelet", "/run/katl/kubernetes/usr/bin/kubelet") },
			want: []string{
				"/usr/bin/kubelet: links to /run/katl/kubernetes/usr/bin/kubelet, outside the payload",
				"/usr/bin/kubelet: is missing from the payload",
			},
		},
		"a program that links within the payload": {
			change: func(payload, _ *fixtureTree) {
				payload.file("usr/bin/socat1", "socat")
				payload.link("usr/bin/socat", "socat1")
			},
		},
		"a build ID link": {
			change: func(payload, _ *fixtureTree) {
				payload.link("usr/lib/.build-id/0a/1b2c", "../../../../usr/bin/kubelet")
			},
		},
		"an extra unit": {
			change: func(payload, _ *fixtureTree) { payload.file("usr/lib/systemd/system/extra.service", "[Unit]\n") },
			want:   []string{"/usr/lib/systemd/system/extra.service: is not a path a Kubernetes payload may hold"},
		},
		"an SSH unit in a new payload": {
			change: func(payload, _ *fixtureTree) { payload.file("usr/lib/systemd/system/ssh.socket", "[Socket]\n") },
			want:   []string{"/usr/lib/systemd/system/ssh.socket: is not a path a Kubernetes payload may hold"},
		},
		"an SSH unit in a published payload": {
			change:    func(payload, _ *fixtureTree) { payload.file("usr/lib/systemd/system/ssh.socket", "[Socket]\n") },
			published: true,
		},
		"a missing kubelet drop-in": {
			change: func(payload, _ *fixtureTree) {
				payload.remove("usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf")
			},
			want: []string{"/usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf: is missing from the payload"},
		},
		"another runtime interface": {
			change: func(_, root *fixtureTree) {
				root.file("usr/lib/os-release", "ID=katlos\nVERSION_ID=\"2028.1.0\"\nSYSEXT_LEVEL=katl-runtime-2\n")
			},
			want: []string{`has SYSEXT_LEVEL="katl-runtime-1", but the root has "katl-runtime-2" (KatlOS 2028.1.0)`},
		},
		"a path the root already has": {
			change: func(_, root *fixtureTree) { root.file("usr/bin/socat", "base") },
			want:   []string{"/usr/bin/socat: replaces a path of the root"},
		},
		"the program link a root mounts the payload through": {
			change: func(_, root *fixtureTree) { root.link("usr/bin/kubeadm", "/run/katl/kubernetes/usr/bin/kubeadm") },
		},
		"a program link to another place": {
			change: func(_, root *fixtureTree) { root.link("usr/bin/kubeadm", "/run/katl/bin/kubeadm") },
			want:   []string{"/usr/bin/kubeadm: replaces a path of the root"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			payload, root := newPayload(t), newRoot(t)
			if test.change != nil {
				test.change(payload, root)
			}

			err := RuntimeCheck{Payload: payload.dir, Root: root.dir, Published: test.published}.Run()

			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("Run() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Run() accepted the payload, want %q", test.want)
			}
			lines := strings.Split(err.Error(), "\n")
			if len(lines) != len(test.want) {
				t.Fatalf("Run() problems = %q, want %q", lines, test.want)
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Run() error = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestCheckProgramLinks(t *testing.T) {
	programs := []string{"kubeadm", "kubelet", "kubectl", "crictl", "ethtool", "socat"}
	tests := map[string]struct {
		change func(root *fixtureTree)
		want   []string
	}{
		"every program linked": {},
		"the helpers left out": {
			change: func(root *fixtureTree) {
				root.remove("usr/bin/ethtool")
				root.remove("usr/bin/socat")
			},
			want: []string{"/usr/bin/ethtool: is not a link", "/usr/bin/socat: is not a link"},
		},
		"a program in the base": {
			change: func(root *fixtureTree) { root.file("usr/bin/socat", "socat") },
			want:   []string{"/usr/bin/socat: is not a link"},
		},
		"a link to another program": {
			change: func(root *fixtureTree) { root.link("usr/bin/kubelet", "/run/katl/kubernetes/usr/bin/kubeadm") },
			want:   []string{"/usr/bin/kubelet: links to /run/katl/kubernetes/usr/bin/kubeadm"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := &fixtureTree{t: t, dir: t.TempDir()}
			for _, program := range programs {
				root.link("usr/bin/"+program, "/run/katl/kubernetes/usr/bin/"+program)
			}
			if test.change != nil {
				test.change(root)
			}

			err := CheckProgramLinks(root.dir)

			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("CheckProgramLinks() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("CheckProgramLinks() accepted the root, want %q", test.want)
			}
			if lines := strings.Split(err.Error(), "\n"); len(lines) != len(test.want) {
				t.Fatalf("CheckProgramLinks() problems = %q, want %q", lines, test.want)
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("CheckProgramLinks() error = %v, want %q", err, want)
				}
			}
		})
	}
}

type fixtureTree struct {
	t   *testing.T
	dir string
}

func (f *fixtureTree) file(name, content string) {
	f.t.Helper()
	f.remove(name)
	if err := os.WriteFile(f.parent(name), []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixtureTree) link(name, target string) {
	f.t.Helper()
	f.remove(name)
	if err := os.Symlink(target, f.parent(name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixtureTree) remove(name string) {
	f.t.Helper()
	if err := os.RemoveAll(filepath.Join(f.dir, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixtureTree) parent(name string) string {
	f.t.Helper()
	full := filepath.Join(f.dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return full
}

func newPayload(t *testing.T) *fixtureTree {
	t.Helper()
	payload := &fixtureTree{t: t, dir: t.TempDir()}
	for _, program := range []string{"kubeadm", "kubelet", "kubectl", "crictl", "ethtool", "socat"} {
		payload.file("usr/bin/"+program, "#!/bin/sh\n")
	}
	payload.file("usr/lib/systemd/system/kubelet.service", "[Service]\n")
	payload.file("usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf", "[Service]\n")
	payload.file("usr/lib/extension-release.d/extension-release.katl-kubernetes", "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\n")
	return payload
}

func newRoot(t *testing.T) *fixtureTree {
	t.Helper()
	root := &fixtureTree{t: t, dir: t.TempDir()}
	root.file("usr/lib/os-release", "ID=katlos\nVERSION_ID=\"2027.1.1\"\nSYSEXT_LEVEL=katl-runtime-1\n")
	root.link("lib64", "usr/lib64")
	root.file("usr/lib64/ld-linux-x86-64.so.2", string(elftest.Build(elftest.Object{})))
	root.file("usr/lib64/libssl.so.4", string(elftest.Build(elftest.Object{
		Defines: []elftest.Symbol{{Name: "SSL_new", Version: "OPENSSL_4.0"}},
	})))
	root.file("usr/lib64/libc.so.6", string(elftest.Build(elftest.Object{
		Defines: []elftest.Symbol{{Name: "pthread_create", Version: "GLIBC_2.2.5"}},
	})))
	root.file("usr/lib64/libpthread.so.0", string(elftest.Build(elftest.Object{
		Needed:  []string{"libc.so.6"},
		Defines: []elftest.Symbol{{Name: "__libpthread_version_placeholder", Version: "GLIBC_2.2.5"}},
	})))
	return root
}
