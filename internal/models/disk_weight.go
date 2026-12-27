package models

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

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
