package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type activityOrderResponse struct {
	Order      []string `json:"order"`
	Deprecated bool     `json:"deprecated,omitempty"`
}

func validActivityID(id string) bool {
	if id == "schedule" || id == "knowledge" {
		return true
	}
	parts := strings.Split(id, "/")
	return len(parts) == 2 && validExtensionName(parts[0]) && validExtensionName(parts[1])
}

func validActivityOrder(order []string) bool {
	if order == nil || len(order) > 256 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range order {
		if !validActivityID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (s *Server) activityOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var requested activityOrderResponse
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var extra any
		if err := dec.Decode(&requested); err != nil || dec.Decode(&extra) != io.EOF || !validActivityOrder(requested.Order) {
			http.Error(w, "order must be at most 256 unique built-in or extension/view identifiers", http.StatusBadRequest)
			return
		}
		// Writing activity order to _meta.yaml is retired; persist via /api/preferences instead.
		w.Header().Set("Deprecation", "true")
		writeJSON(w, http.StatusOK, activityOrderResponse{Order: requested.Order, Deprecated: true})
		return
	}
	root, err := os.OpenRoot(s.currentVault().Root())
	if err != nil {
		http.Error(w, "vault unavailable", 500)
		return
	}
	defer root.Close()
	info, err := root.Lstat("_meta.yaml")
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, 200, activityOrderResponse{Order: []string{}})
		return
	}
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "_meta.yaml must be a regular project file", http.StatusConflict)
		return
	}
	raw, err := root.ReadFile("_meta.yaml")
	if err != nil {
		http.Error(w, "cannot read _meta.yaml", 500)
		return
	}
	doc, err := activityMetadata(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	zen, err := metadataValue(doc, "zennotes")
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	orderNode, err := metadataValue(zen, "activity_order")
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	order := []string{}
	if orderNode != nil {
		if err := orderNode.Decode(&order); err != nil || !validActivityOrder(order) {
			http.Error(w, "invalid stored activity_order", http.StatusConflict)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, 200, activityOrderResponse{Order: order})
}

func activityMetadata(raw []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc, extra yaml.Node
	err := dec.Decode(&doc)
	if err == io.EOF {
		return nil, nil
	}
	if err != nil || dec.Decode(&extra) != io.EOF {
		return nil, errors.New("_meta.yaml must contain one YAML document")
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	node := doc.Content[0]
	if node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("_meta.yaml must contain a mapping")
	}
	return node, nil
}

func metadataValue(mapping *yaml.Node, key string) (*yaml.Node, error) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, nil
	}
	var value *yaml.Node
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != key {
			continue
		}
		if value != nil {
			return nil, fmt.Errorf("duplicate metadata key %s", key)
		}
		value = mapping.Content[i+1]
	}
	return value, nil
}

