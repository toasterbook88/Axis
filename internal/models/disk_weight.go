package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/persist"
)

// Reject conflicting inventory identities before encoding/json can
// overwrite a field. Ignore the shape and spelling of extension data.
func checkInventoryFields(data []byte, fields ...string) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return err // The typed decoder handles non-objects and null.
	}
	seen := make(map[string]bool, len(fields))
	var value json.RawMessage
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		for _, name := range fields {
			if !strings.EqualFold(key.(string), name) {
				continue
			}
			if seen[name] {
				return fmt.Errorf("duplicate inventory field %q", name)
			}
			seen[name] = true
			break
		}
		if err := d.Decode(&value); err != nil {
			return err
		}
	}
	return nil
}

// JSON silently replaces invalid bytes with U+FFFD. Keep such an entry
// visible with an escaped path and the existing inventory-only kind so a
// reader cannot select a different file after a snapshot round trip.
func (w DiskWeight) MarshalJSON() ([]byte, error) {
	type wire DiskWeight
	if !utf8.ValidString(w.Path) {
		w.Kind = "unknown"
		w.Path = strconv.Quote(w.Path)
	}
	if !utf8.ValidString(w.Name) {
		w.Kind = "unknown"
		w.Name = strconv.Quote(w.Name)
	}
	return json.Marshal(wire(w))
}

// UnmarshalJSON keeps unpaired surrogate escapes from remote filesystem
// inventories visible without allowing a lossy name or path to be used.
// Preserve the rest of the snapshot and tolerate new inventory fields.
func (w *DiskWeight) UnmarshalJSON(data []byte) error {
	if err := checkInventoryFields(data, "name", "path", "bytes", "format", "volume", "source", "kind"); err != nil {
		return err
	}
	type wire DiskWeight
	var row wire
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	if !persist.ValidJSONUnicode(data) {
		var labels struct{ Name, Path json.RawMessage }
		if err := json.Unmarshal(data, &labels); err != nil {
			return err
		}
		row.Kind = "unknown"
		if !persist.ValidJSONUnicode(labels.Name) {
			row.Name = strconv.Quote(string(labels.Name))
		}
		if !persist.ValidJSONUnicode(labels.Path) {
			row.Path = strconv.Quote(string(labels.Path))
		}
	}
	*w = DiskWeight(row)
	return nil
}

// Runnable reports whether a runtime can serve the weight as found: GGUF,
// safetensors, and Ollama models (and projectors alongside them). Bundles of
// kind unknown (Core AI, Core ML) are inventory only.
func (w DiskWeight) Runnable() bool {
	return w.Kind != "unknown" && utf8.ValidString(w.Path) && utf8.ValidString(w.Name)
}

// RunnableDiskWeights filters weights to the ones a runtime can serve.
func RunnableDiskWeights(ws []DiskWeight) []DiskWeight {
	var out []DiskWeight
	for _, w := range ws {
		if w.Runnable() {
			out = append(out, w)
		}
	}
	return out
}

// SameOllamaName considers an omitted tag equivalent to latest. A colon
// in the registry's port does not tag the last path component.
func SameOllamaName(a, b string) bool {
	addTag := func(s string) string {
		if !strings.Contains(path.Base(s), ":") {
			return s + ":latest"
		}
		return s
	}
	return a != "" && b != "" && strings.EqualFold(addTag(a), addTag(b))
}

// MatchesManifestName recognizes the short label retained by collectors
// and qualified names in the manifest path without changing the catalog.
func (w DiskWeight) MatchesManifestName(input string) bool {
	if !isOllamaArtifact(w.ModelFormat(), w.Source, w.Path) {
		return false
	}
	if SameOllamaName(w.Name, input) {
		return true
	}
	_, rel, found := strings.Cut("/"+path.Clean(w.Path), "/.ollama/models/manifests/")
	if !found {
		return false
	}
	fields := strings.Split(rel, "/")
	if len(fields) < 2 {
		return false
	}
	// A three-component path can name an untagged model in any
	// namespace. The collector's short label alone cannot disambiguate
	// this from a tagged model without a namespace.
	matches := func(name string) bool {
		_, short, ok := strings.Cut(name, "/")
		return SameOllamaName(name, input) || SameOllamaName(path.Base(name), input) ||
			(ok && SameOllamaName(short, input))
	}
	if len(fields) == 3 && matches(rel) {
		return true
	}
	if len(fields) < 4 && fields[len(fields)-2] == "library" {
		return matches(rel)
	}
	return matches(strings.Join(fields[:len(fields)-1], "/") + ":" + fields[len(fields)-1])
}
