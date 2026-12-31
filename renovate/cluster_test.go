package renovate_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestClusterPreset runs Renovate with cluster.json against a repository on a
// local Forgejo and a stand-in registry, and compares what each branch changes.
// It needs renovate and forgejo; scripts/renovate-test provides them.
func TestClusterPreset(t *testing.T) {
	if os.Getenv("KATL_RENOVATE_TEST") != "1" {
		t.Skip("run with scripts/renovate-test")
	}

	registry := newRegistry(t, map[string][]string{
		"katl-dev/kubernetes": {
			compatible("v1.36.1", 1), compatible("v1.36.8", 1),
			compatible("v1.37.0", 1), compatible("v1.37.4", 1),
			// Beyond the next minor.
			compatible("v1.38.1", 1),
			// Pushed and not promoted, and promoted only for another interface.
			"v1.36.9", "v1.36.9-1", compatible("v1.36.10", 2), "v1.37.9-1", compatible("v1.37.10", 2),
		},
		// Only build numbers differ.
		"katl-dev/extensions/frr": {"10.0.0-katl.1", "10.0.0-katl.2", "10.0.0-katl.10"},
		"katl-dev/extensions/bird": {
			"3.4.0-katl.1", "3.4.0-katl.2", "3.4.0-katl.10", "3.4.1-katl.1", "3.5.0-rc.1-katl.1",
		},
		"katl-dev/extensions/chrony": {"4.6.0-katl.10", "4.6.1-katl.1"},
		"katl-dev/katl/extensions/drbd": {
			"v3.3.1-katl.4", "v3.4.0-katl.4", "v3.4.0-katl.9",
		},
		// The newest tag, whose pinned digest the registry no longer serves.
		"katl-dev/extensions/rebuilt": {"1.0.0-katl.1"},
		"katl-dev/extensions/other":   {"1.0.0-katl.1", "1.0.0-katl.2"},
	})
	ref := func(repository, tag string) string {
		return "ghcr.io/" + repository + ":" + tag
	}
	pinned := func(repository, tag string) string {
		return ref(repository, tag) + "@" + digest(repository, tag)
	}
	stale := "sha256:" + strings.Repeat("0", 64)

	cluster := fmt.Sprintf(`apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: home
spec:
  kubernetes:
    version: "v1.36.1" # upgraded by katlctl kubernetes upgrade
  defaults:
    systemExtensions:
      - bundle: %s
      # - bundle: %s
      - bundle: "%s" # DRBD
      - bundle: %s
      - bundle: %s@%s
  nodes:
    - name: cp-1
      systemExtensions:
        - bundle: %s
`,
		pinned("katl-dev/extensions/bird", "3.4.0-katl.1"),
		pinned("katl-dev/extensions/other", "1.0.0-katl.1"),
		pinned("katl-dev/katl/extensions/drbd", "v3.3.1-katl.4"),
		ref("katl-dev/extensions/chrony", "4.6.0-katl.10"),
		ref("katl-dev/extensions/rebuilt", "1.0.0-katl.1"), stale,
		pinned("katl-dev/extensions/frr", "10.0.0-katl.1"),
	)
	// Only the ClusterConfig document of a file is read.
	multi := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
spec:
  kubernetes:
    version: v1.36.1
  bundle: %[1]s
---
apiVersion: v1
kind: ConfigMap
data:
  bundle: %[1]s
`, pinned("katl-dev/extensions/other", "1.0.0-katl.1"))
	files := map[string]string{
		"clusters/home.yaml": cluster,
		"apps.yaml":          multi,
		"chart.yaml":         "kind: ClusterConfig\nspec: {{ .Values.spec }}\n  kubernetes: [\n",
		"renovate.json": `{
  "extends": ["config:best-practices", "local>katl-dev/katl//renovate/cluster"],
  "minimumReleaseAge": "3 days",
  "configMigration": false,
  "dependencyDashboard": false,
  "prHourlyLimit": 0,
  "prConcurrentLimit": 0,
  "branchConcurrentLimit": 0
}
`,
	}

	preset, err := os.ReadFile("cluster.json")
	if err != nil {
		t.Fatal(err)
	}
	forge := startForge(t)
	forge.createRepository(t, "katl-dev", "katl", map[string]string{"renovate/cluster.json": string(preset)})
	forge.createRepository(t, "home", "cluster", files)

	runRenovate(t, forge, registry, "home/cluster")

	// Each branch is described by the lines it replaces, as "old => new".
	var got []string
	for _, branch := range forge.branches(t, "home", "cluster") {
		if branch == "main" {
			continue
		}
		var changes []string
		for _, name := range slices.Sorted(maps.Keys(files)) {
			before := strings.Split(files[name], "\n")
			after := strings.Split(forge.file(t, "home", "cluster", branch, name), "\n")
			if len(before) != len(after) {
				t.Errorf("branch %s changed the line count of %s", branch, name)
				continue
			}
			for i := range before {
				if before[i] != after[i] {
					changes = append(changes, name+": "+strings.TrimSpace(before[i])+" => "+strings.TrimSpace(after[i]))
				}
			}
		}
		if len(changes) == 0 {
			t.Errorf("branch %s changes none of the files", branch)
		}
		got = append(got, strings.Join(changes, "\n"))
	}
	slices.Sort(got)

	version := func(to string) string {
		return `clusters/home.yaml: version: "v1.36.1" # upgraded by katlctl kubernetes upgrade => version: "` + to + `" # upgraded by katlctl kubernetes upgrade`
	}
	bundle := func(from, to string) string {
		return "clusters/home.yaml: - bundle: " + from + " => - bundle: " + to
	}
	want := []string{
		version("v1.36.8"),
		version("v1.37.4"),
		bundle(pinned("katl-dev/extensions/bird", "3.4.0-katl.1"), pinned("katl-dev/extensions/bird", "3.4.1-katl.1")),
		bundle(pinned("katl-dev/extensions/frr", "10.0.0-katl.1"), pinned("katl-dev/extensions/frr", "10.0.0-katl.10")),
		bundle(`"`+pinned("katl-dev/katl/extensions/drbd", "v3.3.1-katl.4")+`" # DRBD`, `"`+pinned("katl-dev/katl/extensions/drbd", "v3.4.0-katl.9")+`" # DRBD`),
		bundle(ref("katl-dev/extensions/chrony", "4.6.0-katl.10"), pinned("katl-dev/extensions/chrony", "4.6.0-katl.10")),
		bundle(ref("katl-dev/extensions/chrony", "4.6.0-katl.10"), pinned("katl-dev/extensions/chrony", "4.6.1-katl.1")),
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Renovate branches change:\n%s\nwant:\n%s", strings.Join(got, "\n--\n"), strings.Join(want, "\n--\n"))
	}
}

func compatible(version string, runtime int) string {
	return fmt.Sprintf("compatible-%s-x86_64-katl-runtime-%d", version, runtime)
}

func manifest(repository, tag string) []byte {
	return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[],"annotations":{"name":"%s:%s"}}`, repository, tag)
}

func digest(repository, tag string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(manifest(repository, tag)))
}

// newRegistry serves the tags and manifests of the given repositories. Like
// ghcr.io, it reports no release timestamps.
func newRegistry(t *testing.T, tags map[string][]string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v2/")
		if path == "" {
			return
		}
		if repository, ok := strings.CutSuffix(path, "/tags/list"); ok && tags[repository] != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"name": repository, "tags": tags[repository]})
			return
		}
		if repository, tag, ok := strings.Cut(path, "/manifests/"); ok && slices.Contains(tags[repository], tag) {
			body := manifest(repository, tag)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", digest(repository, tag))
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			if r.Method != http.MethodHead {
				w.Write(body)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

type forge struct {
	url, token string
}

func startForge(t *testing.T) forge {
	dir := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	listener.Close()

	config := filepath.Join(dir, "app.ini")
	root := fmt.Sprintf("http://%s/", address)
	ini := fmt.Sprintf(`WORK_PATH = %[1]s
[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = %[2]d
ROOT_URL = %[3]s
DISABLE_SSH = true
OFFLINE_MODE = true
[database]
DB_TYPE = sqlite3
PATH = %[1]s/forge.db
[security]
INSTALL_LOCK = true
[log]
LEVEL = Error
`, dir, address.Port, root)
	if err := os.WriteFile(config, []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command("forgejo", append([]string{"--config", config}, args...)...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "USER="+os.Getenv("USER"))
		return cmd
	}
	run := func(args ...string) string {
		cmd := command(args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("forgejo %v: %v\n%s%s", args, err, out, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	run("migrate")
	run("admin", "user", "create", "--admin", "--username", "bot", "--email", "bot@example.invalid", "--password", "local-test-only-1", "--must-change-password=false")
	token := run("admin", "user", "generate-access-token", "--username", "bot", "--scopes", "all", "--raw")

	log, err := os.Create(filepath.Join(dir, "web.log"))
	if err != nil {
		t.Fatal(err)
	}
	server := command("web")
	server.Stdout, server.Stderr = log, log
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Process.Kill()
		server.Wait()
		log.Close()
	})

	f := forge{url: root, token: token}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		response, err := http.Get(root + "api/v1/version")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return f
			}
		}
		if time.Now().After(deadline) {
			output, _ := os.ReadFile(log.Name())
			t.Fatalf("forgejo did not start: %v\n%s", err, output)
		}
	}
}

func (f forge) call(t *testing.T, method, path string, body, result any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(method, f.url+"api/v1/"+path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "token "+f.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	output, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode >= 300 {
		t.Fatalf("%s %s: %s: %s", method, path, response.Status, output)
	}
	if result != nil {
		if err := json.Unmarshal(output, result); err != nil {
			t.Fatal(err)
		}
	}
}

func (f forge) createRepository(t *testing.T, owner, name string, files map[string]string) {
	t.Helper()
	f.call(t, http.MethodPost, "orgs", map[string]any{"username": owner}, nil)
	f.call(t, http.MethodPost, "orgs/"+owner+"/repos", map[string]any{"name": name, "auto_init": true, "default_branch": "main"}, nil)
	var changes []map[string]any
	for path, content := range files {
		changes = append(changes, map[string]any{"operation": "create", "path": path, "content": base64.StdEncoding.EncodeToString([]byte(content))})
	}
	f.call(t, http.MethodPost, "repos/"+owner+"/"+name+"/contents", map[string]any{"files": changes, "message": "fixtures"}, nil)
}

func (f forge) branches(t *testing.T, owner, name string) []string {
	t.Helper()
	var branches []struct{ Name string }
	f.call(t, http.MethodGet, "repos/"+owner+"/"+name+"/branches?limit=50", nil, &branches)
	names := make([]string, len(branches))
	for i, branch := range branches {
		names[i] = branch.Name
	}
	return names
}

func (f forge) file(t *testing.T, owner, name, branch, path string) string {
	t.Helper()
	var file struct{ Content string }
	f.call(t, http.MethodGet, "repos/"+owner+"/"+name+"/contents/"+path+"?ref="+url.QueryEscape(branch), nil, &file)
	content, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// runRenovate runs one Renovate pass over the repository, with ghcr.io answered
// by the stand-in registry and every address off loopback unreachable.
func runRenovate(t *testing.T, f forge, registry *httptest.Server, repository string) {
	t.Helper()
	dir := t.TempDir()
	host := strings.TrimPrefix(registry.URL, "http://")
	config, err := json.Marshal(map[string]any{
		"platform":        "forgejo",
		"endpoint":        f.url,
		"token":           f.token,
		"repositories":    []string{repository},
		"onboarding":      false,
		"gitAuthor":       "bot <bot@example.invalid>",
		"baseDir":         filepath.Join(dir, "work"),
		"registryAliases": map[string]string{"ghcr.io": host},
		"hostRules":       []map[string]any{{"matchHost": host, "insecureRegistry": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "renovate")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"RENOVATE_CONFIG_FILE=" + path,
		"LOG_LEVEL=debug",
		"LOG_FORMAT=json",
		"HTTP_PROXY=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1",
	}
	output, err := cmd.CombinedOutput()
	for _, line := range strings.Split(string(output), "\n") {
		var entry struct{ Level int }
		// 50 is the logger's error level.
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Level >= 50 {
			t.Errorf("Renovate logged an error: %s", line)
		}
	}
	if err != nil || t.Failed() || os.Getenv("KATL_RENOVATE_LOG") != "" {
		t.Logf("renovate output:\n%s", output)
	}
	if err != nil {
		t.Fatalf("renovate: %v", err)
	}
}
