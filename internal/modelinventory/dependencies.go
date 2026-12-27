package modelinventory

import (
	"bytes"
	"io"
	"os"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

type Reference struct {
	Field string `json:"field"`
	Line  int    `json:"line"`
}

type DependencySource struct {
	Source  string      `json:"source"`
	State   string      `json:"state"`
	Matches []Reference `json:"matches"`
}

type DependencyReport struct {
	Scope                string             `json:"scope"`
	RetirementAuthorized bool               `json:"retirement_authorized"`
	Sources              []DependencySource `json:"sources"`
}

// Dependencies reports saved selectors, including those on disabled routes.
// Only publish matches after the entire document has been inspected.
func Dependencies(id, path string) DependencyReport {
	src := DependencySource{Source: "axis", State: "unobserved", Matches: []Reference{}}
	matches := []Reference{}
	if root := dependencyDocument(path); root != nil && scanSelectors(root, nil, strings.TrimSpace(id), &matches) {
		src.State, src.Matches = "inspected", matches
	}
	return DependencyReport{Scope: "local_ai_roles_and_bindings", Sources: []DependencySource{src}}
}

func dependencyDocument(path string) *yaml.Node {
	const limit = 4 << 20
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if dec.Decode(&doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || dec.Decode(&yaml.Node{}) != io.EOF {
		return nil
	}
	return doc.Content[0]
}

// Only these paths impose a shape or yield a public field label. The middle
// component is a role name or a sequence position and never leaves the scan.
func selectorShape(path []string) (yaml.Kind, string) {
	switch len(path) {
	case 1:
		switch path[0] {
		case "roles":
			return yaml.MappingNode, ""
		case "bindings":
			return yaml.SequenceNode, ""
		}
	case 2:
		if path[0] == "roles" || path[0] == "bindings" {
			return yaml.MappingNode, ""
		}
	case 3:
		if path[0] == "roles" && path[2] == "model" {
			return yaml.ScalarNode, "role.model"
		}
		if path[0] == "bindings" && (path[2] == "runtime_model" || path[2] == "wire_model") {
			return yaml.ScalarNode, path[2]
		}
	}
	return 0, ""
}

// Reject ambiguity anywhere in the document without expanding aliases.
func scanSelectors(n *yaml.Node, path []string, id string, matches *[]Reference) bool {
	kind, field := selectorShape(path)
	// The loader treats a null roles or bindings container as empty. Keep
	// checking the other container, but reject malformed entries as before.
	if len(path) == 1 && kind != 0 && n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null" {
		var value any
		return n.Decode(&value) == nil && value == nil
	}
	if len(path) > 64 || (kind != 0 && kind != n.Kind) {
		return false
	}
	switch n.Kind {
	case yaml.MappingNode:
		seen := make(map[string]bool)
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			var key string
			if k.Kind != yaml.ScalarNode || k.ShortTag() == "!!merge" || k.Decode(&key) != nil || seen[key] {
				return false
			}
			seen[key] = true
			if !scanSelectors(n.Content[i+1], append(path, key), id, matches) {
				return false
			}
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if !scanSelectors(item, append(path, ""), id, matches) {
				return false
			}
		}
	case yaml.ScalarNode:
		if field != "" {
			var value string
			if n.Decode(&value) != nil {
				return false
			}
			if id != "" && strings.TrimSpace(value) == id {
				*matches = append(*matches, Reference{field, n.Line})
			}
		}
	default:
		return false
	}
	return true
}
