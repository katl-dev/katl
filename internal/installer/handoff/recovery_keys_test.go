package handoff

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

const testRecoveryKey = "cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv-cbdefghi-jklnrtuv"

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	response, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(data)
}

func postKeys(t *testing.T, url, key string) string {
	t.Helper()
	status, body := post(t, url+"/v1/recovery-keys", `{"keys":{"state":"`+key+`"}}`)
	var response RecoveryKeysResponse
	if err := json.Unmarshal([]byte(body), &response); err != nil || status != http.StatusOK || response.Reference == "" {
		t.Fatalf("POST recovery keys = %d %s (%v), want a reference", status, body, err)
	}
	return response.Reference
}

func encryptedManifestJSON() string {
	return string(bytes.Replace(validManifestJSON(), []byte(`"targetDisk": {`),
		[]byte(`"state": {"encryption": {"type": "luks2", "unlock": {"tpm2": {}}}}, "targetDisk": {`), 1))
}

func TestRecoveryKeysRefusesMalformedKeys(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	for name, body := range map[string]string{
		"zero length":        `{"keys":{"state":""}}`,
		"truncated":          `{"keys":{"state":"` + testRecoveryKey[:len(testRecoveryKey)-1] + `"}}`,
		"newline terminated": `{"keys":{"state":"` + testRecoveryKey + `\n"}}`,
		"no keys":            `{"keys":{}}`,
		"unknown field":      `{"key":"` + testRecoveryKey + `"}`,
		"not JSON":           testRecoveryKey,
	} {
		status, response := post(t, ts.URL+"/v1/recovery-keys", body)

		if status != http.StatusBadRequest || strings.Contains(response, testRecoveryKey[:8]) {
			t.Errorf("%s: POST = %d %q, want 400 without the key", name, status, response)
		}
	}
}

func TestInstallNamesTheLatestRecoveryKeys(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	replaced := postKeys(t, ts.URL, testRecoveryKey)
	latestKey := strings.Repeat("vutrnlkj-", 7) + "vutrnlkj"
	latest := postKeys(t, ts.URL, latestKey)

	for name, url := range map[string]string{
		"replaced reference": ts.URL + "/v1/install?recoveryKeys=" + replaced,
		"no reference":       ts.URL + "/v1/install",
	} {
		if status, response := post(t, url, encryptedManifestJSON()); status == http.StatusOK || strings.Contains(response, testRecoveryKey) || server.Status().State != HandoffWaiting {
			t.Fatalf("%s: POST install = %d %q, want a refusal that leaves the installer waiting", name, status, response)
		}
	}
	status, response := post(t, ts.URL+"/v1/install?recoveryKeys="+latest, encryptedManifestJSON())
	if status != http.StatusOK {
		t.Fatalf("POST install = %d %q, want 200", status, response)
	}

	if got := string(server.RecoveryKeys()["state"].Secret()); got != latestKey {
		t.Errorf("state key is not the one posted last")
	}
	if strings.Contains(response, latestKey) {
		t.Errorf("install response carries the key: %s", response)
	}
	if status, _ := post(t, ts.URL+"/v1/recovery-keys", `{"keys":{"state":"`+testRecoveryKey+`"}}`); status != http.StatusConflict {
		t.Errorf("POST recovery keys after acceptance = %d, want 409", status)
	}

	// A retry after a refusal needs the keys posted again.
	if !server.PrepareRetry(installstatus.New(installstatus.StateInstallRefused, server.Status().InstallStatus.UpdatedAt)) {
		t.Fatal("PrepareRetry() = false")
	}
	if status, _ := post(t, ts.URL+"/v1/install?recoveryKeys="+latest, encryptedManifestJSON()); status != http.StatusConflict {
		t.Errorf("POST install with the earlier attempt's reference = %d, want 409", status)
	}
}
