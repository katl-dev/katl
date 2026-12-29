package handoff

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"

	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// RecoveryKeysQuery names, on an install request, the key set it installs with.
const RecoveryKeysQuery = "recoveryKeys"

// RecoveryKeysRequest carries the recovery keys of the volumes an install is to
// encrypt, by volume name.
type RecoveryKeysRequest struct {
	Keys map[string]string `json:"keys"`
}

// RecoveryKeysResponse is the reference an install request names the posted
// keys by. A later post replaces the keys and their reference.
type RecoveryKeysResponse struct {
	Reference string `json:"reference"`
}

type stagedKeys struct {
	reference string
	keys      map[string]recoverykey.Key
}

type requestError struct {
	status  int
	message string
}

func (e *requestError) Error() string { return e.message }

// RecoveryKeys returns the keys the accepted request named, if it requests
// encryption.
func (s *HandoffServer) RecoveryKeys() map[string]recoverykey.Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.recoveryKeys)
}

// handleRecoveryKeys stages one key set. No response or error repeats any part
// of the request, which holds the keys.
func (s *HandoffServer) handleRecoveryKeys(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read recovery keys", http.StatusBadRequest)
		return
	}
	var request RecoveryKeysRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || len(request.Keys) == 0 {
		http.Error(w, `invalid recovery keys: send {"keys":{"<volume>":"<recovery key>"}}`, http.StatusBadRequest)
		return
	}
	keys := make(map[string]recoverykey.Key, len(request.Keys))
	for name, value := range request.Keys {
		key, err := recoverykey.Parse(value)
		if err != nil {
			http.Error(w, "invalid recovery keys: "+err.Error(), http.StatusBadRequest)
			return
		}
		keys[name] = key
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		http.Error(w, "create a recovery key reference", http.StatusInternalServerError)
		return
	}
	reference := hex.EncodeToString(random[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != HandoffWaiting {
		http.Error(w, "recovery keys are accepted only while waiting for config", http.StatusConflict)
		return
	}
	s.staged = stagedKeys{reference: reference, keys: keys}
	writeJSON(w, RecoveryKeysResponse{Reference: reference})
}

// namedKeys returns the staged keys an install request names, which must hold
// one for everything it creates encrypted. The caller holds s.mu.
func (s *HandoffServer) namedKeys(r *http.Request, installManifest manifest.Manifest) (map[string]recoverykey.Key, *requestError) {
	reference := r.URL.Query().Get(RecoveryKeysQuery)
	if reference != "" && reference != s.staged.reference {
		return nil, &requestError{http.StatusConflict, "the named recovery keys are not the latest ones posted; post this install's recovery keys again"}
	}
	names := installManifest.Install.EncryptedCreations()
	if len(names) == 0 {
		return nil, nil
	}
	if reference == "" {
		return nil, &requestError{http.StatusBadRequest, "the node requests encrypted storage; post its recovery keys to /v1/recovery-keys and name the reference in " + RecoveryKeysQuery}
	}
	for _, name := range names {
		if _, ok := s.staged.keys[name]; !ok {
			return nil, &requestError{http.StatusBadRequest, "the named recovery keys hold none for the " + name + " volume"}
		}
	}
	return maps.Clone(s.staged.keys), nil
}
