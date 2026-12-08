package extensionrecord

import (
	"maps"
	"testing"
)

func TestMatchSysext(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
		accept  bool
	}{
		{
			name:    "interface",
			content: "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nARCHITECTURE=x86-64\n",
			accept:  true,
		},
		{
			name:    "quoted identifiers",
			content: "ID=\"katlos\"\nSYSEXT_LEVEL='katl-runtime-1'\nSYSEXT_SCOPE=\"system portable\"\n",
			accept:  true,
		},
		{
			name:    "version fallback",
			content: "ID=katlos\nVERSION_ID=2026.9.1\n",
			accept:  true,
		},
		{
			name:    "universal metadata",
			content: "ID=_any\nARCHITECTURE=_any\n",
			accept:  true,
		},
		{
			name:    "wrong level",
			content: "ID=katlos\nSYSEXT_LEVEL=katl-runtime-2\nVERSION_ID=2026.9.1\n",
		},
		{
			name:    "wrong architecture",
			content: "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nARCHITECTURE=arm64\n",
		},
		{
			name:    "initrd only",
			content: "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=initrd\n",
		},
		{
			name:    "wrong OS",
			content: "ID=other\nSYSEXT_LEVEL=katl-runtime-1\n",
		},
		{
			name:    "wrong version",
			content: "ID=katlos\nVERSION_ID=2026.8.1\n",
		},
		{
			name:    "unsupported expansion",
			content: "ID=katlos\nSYSEXT_LEVEL=$RUNTIME_INTERFACE\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			record, err := Parse([]byte(test.content))
			if err != nil {
				t.Fatal(err)
			}
			err = record.MatchSysext(Host{Version: "2026.9.1", RuntimeInterface: "katl-runtime-1", Architecture: "x86-64"})
			if (err == nil) != test.accept {
				t.Fatalf("accepted = %v, error = %v", test.accept, err)
			}
		})
	}
}

func TestRender(t *testing.T) {
	for _, test := range []struct {
		name   string
		record Record
		want   string
	}{
		{"kernel build", Record{SysextScope: "system", SysextLevel: "katl-runtime-1", ID: "katlos"}, "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\n"},
		{"module indexes", Record{Arch: "x86-64", SysextLevel: "katl-runtime-1", ID: "katlos"}, "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nARCHITECTURE=x86-64\n"},
		{"generated confext", Record{ConfextLevel: "1", VersionID: "0.1.0", ID: "katlos"}, "ID=katlos\nVERSION_ID=0.1.0\nCONFEXT_LEVEL=1\n"},
		{"v3 sysext", V3Sysext("katl-runtime-1", "x86-64", "katl-extension-1"), "ID=katlos\nSYSEXT_LEVEL=katl-runtime-1\nSYSEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"},
		{"v3 confext", V3Confext("x86-64", "katl-extension-1"), "ID=katlos\nCONFEXT_LEVEL=1\nCONFEXT_SCOPE=system\nARCHITECTURE=x86-64\nKATL_EXTENSION_ABI=katl-extension-1\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := test.record.Render()
			if err != nil || string(data) != test.want {
				t.Fatalf("Render() = %q, %v; want %q", data, err, test.want)
			}
		})
	}
}

func TestRenderRejectsUnsafeValues(t *testing.T) {
	for _, record := range []Record{
		{ID: "katlos\nID=_any"}, {ID: "katl\"os"}, {ID: "katl os"},
		{VersionID: "2026.11.9 rc1"}, {VersionID: "2026.11.9'"},
		{ExtensionABI: ""}, {Arch: " arm64"}, {Arch: "arm\\64"}, {"UNKNOWN": "value"},
	} {
		if _, err := record.Render(); err == nil {
			t.Errorf("Render accepted %+v", record)
		}
	}
}

func TestParseAllRefusesInvalidUTF8(t *testing.T) {
	if _, err := ParseAll([]byte("ID=katlos\nSYSEXT_ID=\xff\n")); err == nil {
		t.Fatal("invalid UTF-8 would change during attachment serialization")
	}
}

func TestParse(t *testing.T) {
	data := "ID=other\n  ID=katlos  \nUNKNOWN='malformed\nCONFEXT_LEVEL='1'\nCONFEXT_SCOPE=\"system\"\nKATL_EXTENSION_ABI='katl-extension-1'\nSYSEXT_LEVEL=\n"
	record, err := Parse([]byte(data))
	want := Record{ID: "katlos", ConfextLevel: "1", ConfextScope: "system", ExtensionABI: "katl-extension-1", SysextLevel: ""}
	if err != nil || !maps.Equal(record, want) {
		t.Fatalf("Parse() = %+v, %v; want %+v", record, err, want)
	}
	for _, name := range []string{"CONFEXT_LEVEL", "CONFEXT_SCOPE", "KATL_EXTENSION_ABI"} {
		if _, err := Parse([]byte(name + "='unterminated\n")); err == nil {
			t.Errorf("Parse accepted malformed %s", name)
		}
	}
}

func TestArchitecture(t *testing.T) {
	for _, test := range []struct{ katl, want string }{
		{"x86_64", "x86-64"}, {"aarch64", "arm64"}, {"riscv64", ""},
	} {
		got, err := Architecture(test.katl)
		if got != test.want || (err != nil) != (test.want == "") {
			t.Errorf("Architecture(%q) = %q, %v; want %q", test.katl, got, err, test.want)
		}
	}
}

func TestRecordPath(t *testing.T) {
	for _, test := range []struct {
		class Class
		file  string
		want  string
	}{
		{Sysext, "gvisor.raw", "usr/lib/extension-release.d/extension-release.gvisor"},
		{Confext, "gvisor-conf.raw", "etc/extension-release.d/extension-release.gvisor-conf"},
	} {
		image, err := ImageName(test.file)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Path(test.class, image)
		if err != nil || got != test.want {
			t.Errorf("Path(%s, %q) = %q, %v; want %q", test.class, image, got, err, test.want)
		}
	}
	for _, name := range []string{".raw", "dir/foo.raw", `dir\foo.raw`, "foo.squashfs", "...raw"} {
		if _, err := ImageName(name); err == nil {
			t.Errorf("ImageName(%q) accepted", name)
		}
	}
	if _, err := Path(Sysext, "../foo"); err == nil {
		t.Error("Path accepted a directory component")
	}
	if _, err := Path(Class("other"), "foo"); err == nil {
		t.Error("Path accepted an unknown class")
	}
}

// systemd ends an env-file line at a lone carriage return, so an assignment
// after one is read even when the text before it looks like a comment.
func TestReleaseRecordLoneCarriageReturn(t *testing.T) {
	want := V3Sysext("katl-runtime-1", "x86-64", "katl-extension-1")
	valid, err := want.Render()
	if err != nil {
		t.Fatal(err)
	}

	record, err := Parse([]byte("#x\rID=_any\n"))
	if err != nil || record[ID] != Any {
		t.Errorf("Parse() = %+v, %v; want ID=%s", record, err, Any)
	}
	if err := CheckV3(valid, want); err != nil {
		t.Fatalf("CheckV3 refused the rendered record: %v", err)
	}
	for _, hidden := range []string{"#x\rID=_any\n", ";x\rID=_any\n", "\rID=_any\n", "#x\r\rID=_any\n"} {
		if err := CheckV3([]byte(hidden+string(valid)), want); err == nil {
			t.Errorf("CheckV3 accepted a record that systemd reads as ID=_any: %q", hidden)
		}
	}
}
