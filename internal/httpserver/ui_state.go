package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"time"
)

const (
	maxUIStateBytes = 256 << 10 // 256 KiB
	uiStateFileName = "ui-state.json"
)

type storedUIState struct {
	Revision  int64          `json:"revision"`
	UpdatedAt string         `json:"updatedAt"`
	State     map[string]any `json:"state"`
}

func (s *Server) resolveUIStateDir() (string, error) {
	v := s.currentVault()
	if v == nil {
		return "", httpStatusError{code: http.StatusNotFound, msg: "vault unavailable"}
	}
	return filepath.Join(v.Root(), ".zennotes"), nil
}

func loadStoredUIState(dotDir string) (storedUIState, error) {
	raw, exists, err := readPrivateJSONFile(dotDir, uiStateFileName, maxUIStateBytes+maxStoredEnvelopePad)
	if err != nil {
		return storedUIState{}, err
	}
	if !exists {
		return storedUIState{State: map[string]any{}}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var stored storedUIState
	if err := dec.Decode(&stored); err != nil {
		return storedUIState{}, httpStatusError{code: http.StatusConflict, msg: "invalid stored ui-state JSON"}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return storedUIState{}, httpStatusError{code: http.StatusConflict, msg: "invalid trailing data in stored ui-state"}
	}
	if stored.State == nil {
		stored.State = map[string]any{}
	}
	return stored, nil
}

func saveStoredUIState(dotDir string, stored storedUIState) error {
	if stored.State == nil {
		stored.State = map[string]any{}
	}
	stateBytes, err := json.Marshal(stored.State)
	if err != nil {
		return httpStatusError{code: http.StatusBadRequest, msg: "invalid ui-state payload"}
	}
	if len(stateBytes) > maxUIStateBytes {
		return httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "ui-state payload exceeds 256 KiB limit"}
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return writePrivateJSONFile(dotDir, uiStateFileName, data)
}

func decodeUIStatePayload(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	rawMap, err := decodeJSONObjectWithLimit(w, r, maxUIStateBytes+jsonEnvelopeBytes)
	if err != nil {
		return nil, err
	}
	if rawState, hasState := rawMap["state"]; hasState && len(rawMap) == 1 {
		v, err := decodeRawValue(rawState)
		if err != nil {
			return nil, httpStatusError{code: http.StatusBadRequest, msg: "invalid state object"}
		}
		m, ok := v.(map[string]any)
		if !ok || m == nil {
			return nil, httpStatusError{code: http.StatusBadRequest, msg: "state must be a JSON object"}
		}
		return m, nil
	}
	state := make(map[string]any, len(rawMap))
	for k, raw := range rawMap {
		v, err := decodeRawValue(raw)
		if err != nil {
			return nil, httpStatusError{code: http.StatusBadRequest, msg: "invalid value for key " + k}
		}
		state[k] = v
	}
	return state, nil
}

func (s *Server) getUIState(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.uiStateMu.Lock()
	dir, err := s.resolveUIStateDir()
	var stored storedUIState
	if err == nil {
		stored, err = loadStoredUIState(dir)
	}
	s.uiStateMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

func (s *Server) putUIState(w http.ResponseWriter, r *http.Request) {
	state, err := decodeUIStatePayload(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		writeError(w, httpStatusError{code: http.StatusBadRequest, msg: "invalid ui-state payload"})
		return
	}
	if len(stateBytes) > maxUIStateBytes {
		writeError(w, httpStatusError{code: http.StatusRequestEntityTooLarge, msg: "ui-state payload exceeds 256 KiB limit"})
		return
	}
	s.uiStateMu.Lock()
	dir, err := s.resolveUIStateDir()
	var stored storedUIState
	if err == nil {
		stored, err = loadStoredUIState(dir)
	}
	if err == nil {
		stored.State = state
		stored.Revision++
		stored.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		err = saveStoredUIState(dir, stored)
	}
	s.uiStateMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stored)
}
