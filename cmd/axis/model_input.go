package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/toasterbook88/axis/internal/models"
)

// Prefer the exact path, then a model name, then a bare filename. Within
// a match class a native row takes precedence over an archived manifest.
func lookupModelWeight(input string, nodes []models.NodeFacts, local bool) (*models.DiskWeight, bool) {
	clean := path.Clean(input)
	bare := !strings.Contains(input, "/")
	var best *models.DiskWeight
	bestRank := 0
	bestNative, ambiguous := false, false
	for _, n := range nodes {
		for i := range n.DiskWeights {
			w := &n.DiskWeights[i]
			if !w.Runnable() {
				continue
			}
			var rank int
			switch {
			case path.Clean(w.Path) == clean:
				rank = 3
			case local:
				continue
			case (bare && strings.EqualFold(w.Name, input)) || w.MatchesManifestName(input):
				rank = 2
			case bare && strings.EqualFold(path.Base(w.Path), input):
				rank = 1
			default:
				continue
			}
			native := models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil
			if rank > bestRank || (rank == bestRank && native && !bestNative) {
				best, bestRank, bestNative, ambiguous = w, rank, native, false
			} else if rank == bestRank && native && bestNative && path.Clean(best.Path) != path.Clean(w.Path) {
				ambiguous = true
			}
		}
	}
	return best, ambiguous
}

// A resident is identified by name and runtime. A bare filename is a
// fallback, and a manifest's byte count describes JSON, not the resident.
func lookupModelResident(input string, nodes []models.NodeFacts) (*models.ResidentModel, error) {
	bare := !strings.Contains(input, "/")
	var match *models.ResidentModel
	var hasOllama, ambiguous bool
	for _, node := range nodes {
		for i := range node.ResidentModels {
			res := &node.ResidentModels[i]
			ollama := strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)
			if res.Name != input && !(bare && strings.EqualFold(res.Name, input)) && !(ollama && models.SameOllamaName(res.Name, input)) {
				continue
			}
			hasOllama = hasOllama || ollama
			if match != nil && (!strings.EqualFold(strings.TrimSpace(match.Runtime), strings.TrimSpace(res.Runtime)) ||
				match.WeightSizeMB != res.WeightSizeMB || match.Name != res.Name) {
				ambiguous = true
			}
			match = res
		}
	}
	// Only Ollama has qualified resident names. Treat other paths as
	// files, but include all runtimes when testing a name for ambiguity.
	if !bare && !hasOllama {
		return nil, nil
	}
	if ambiguous {
		return nil, fmt.Errorf("ambiguous resident %q, supply a weights path or explicit model spec", input)
	}
	return match, nil
}

func residentModelSpec(res models.ResidentModel) models.ModelSpec {
	weightMB := res.WeightSizeMB
	if weightMB <= 0 {
		weightMB = 2048
	}
	format := models.ModelFormatGGUF
	engine := models.EngineLlamaCpp
	if strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama) {
		format = models.ModelFormatOllama
		engine = models.EngineOllama
	}
	return models.ModelSpec{
		Schema:           "axis.model-spec/v1",
		ID:               models.ModelSpecID(res.Name, format, weightMB),
		Name:             res.Name,
		Format:           format,
		Source:           "resident-model",
		ObservedAt:       time.Now().UTC(),
		Accelerators:     []models.AcceleratorType{models.AcceleratorCUDA, models.AcceleratorMetal, models.AcceleratorROCm, models.AcceleratorCPU},
		SupportedEngines: []string{engine},
		ParallelismModes: []string{"single-node"},
		Memory: models.ModelMemoryRequirements{
			WeightSizeMB:      weightMB,
			ContextOverheadMB: 512,
			RuntimeOverheadMB: 256,
			RecommendedVRAMMB: weightMB + 512,
		},
	}
}

// A single placement spec cannot describe different artifacts at the same
// path. A parsed local spec bypasses this inference.
func conflictingNativeWeight(best models.DiskWeight, nodes []models.NodeFacts) bool {
	name := path.Clean(best.Path)
	for _, n := range nodes {
		for _, w := range n.DiskWeights {
			if !w.Runnable() || path.Clean(w.Path) != name || models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) != nil {
				continue
			}
			if w.Bytes != best.Bytes || w.ModelFormat() != best.ModelFormat() {
				return true
			}
		}
	}
	return false
}

func wideTextBOM(b []byte) bool {
	return bytes.HasPrefix(b, []byte("\xff\xfe")) || bytes.HasPrefix(b, []byte("\xfe\xff"))
}

// Preserve indentation unless an exporter added whitespace before a
// byte order mark. JSON needs the UTF-8 marker removed. YAML needs a
// UTF-16 marker retained to select the right byte order.
func modelDocumentStart(data []byte) []byte {
	for {
		text := bytes.TrimLeftFunc(data, unicode.IsSpace)
		switch {
		case bytes.HasPrefix(text, []byte("\xef\xbb\xbf")):
			data = text[3:]
		case wideTextBOM(text):
			return text
		default:
			return data
		}
	}
}

// A GGUF version or the high bytes of a SafeTensors header length
// contain NUL. A text spec may have any filename, even a weights suffix.
func readSpecContent(r io.Reader) ([]byte, error) {
	reader := bufio.NewReader(r)
	header, err := reader.Peek(512)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(header) >= 8 {
		if bytes.HasPrefix(header, []byte("GGUF")) && bytes.IndexByte(header[:8], 0) >= 0 {
			return nil, nil
		}
		// A supported header length fits in 32 bits. Four consecutive
		// NUL bytes cannot occur in valid UTF-16 YAML. Two can.
		size := binary.LittleEndian.Uint64(header[:8])
		if size > 0 && size < 1<<32 {
			if !wideTextBOM(modelDocumentStart(header)) {
				return nil, nil
			}
			// A length can itself begin with a byte order mark.
			if len(header) >= 9 && header[8] == '{' {
				if f, ok := r.(*os.File); ok {
					fi, err := f.Stat()
					if err != nil {
						return nil, err
					}
					if fi.Size() < int64(size)+8 {
						return nil, fmt.Errorf("incomplete binary header")
					}
				}
				return nil, nil
			}
		}
	}
	// Container headers can include punctuation in arbitrary binary
	// fields, including the gzip timestamp. Do not decompress them.
	if bytes.HasPrefix(header, []byte("\x1f\x8b\x08")) || bytes.HasPrefix(header, []byte("PK\x03\x04")) {
		return nil, nil
	}
	// Validate just the first tar block. Member names can look like
	// YAML or JSON. Never open, extract or scan the archive contents.
	if len(header) == 512 && bytes.IndexByte(header, 0) >= 0 {
		member, err := tar.NewReader(bytes.NewReader(header)).Next()
		// PAX and GNU extended headers need the following block.
		if member != nil || (errors.Is(err, io.ErrUnexpectedEOF) && string(header[257:262]) == "ustar") {
			return nil, nil
		}
	}
	return io.ReadAll(reader)
}

// Verify the opened descriptor. An unconnected pipe must never stall
// discovery, including when a path changes after its initial stat.
func openModelDocument(input string) (*os.File, error) {
	file, err := os.OpenFile(input, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("model input must be a regular file")
	}
	return file, nil
}

func localModelSpec(input string) (*models.ModelSpec, error) {
	file, err := openModelDocument(input)
	if err != nil {
		return nil, fmt.Errorf("open local model input: %w", err)
	}
	defer file.Close()
	content, err := readSpecContent(file)
	if err != nil {
		return nil, fmt.Errorf("read local model input: %w", err)
	}
	if len(content) == 0 {
		return nil, nil
	}
	var spec models.ModelSpec
	declared, err := decodeModelDocument(content, &spec)
	if err == nil && !declared {
		return nil, nil
	}
	if err == nil {
		err = spec.Validate()
	}
	if err != nil {
		return nil, fmt.Errorf("invalid model spec: %w", err)
	}
	return &spec, nil
}

// A generic archive can share fields such as id, source and format with
// ModelSpec yet use different types. Classify before typed decoding.
type modelFields struct {
	declared, id, name, format, memory bool
}

func (f *modelFields) observe(key, value string) {
	switch {
	case strings.EqualFold(key, "schema") && value == "axis.model-spec/v1",
		strings.EqualFold(key, "weights_path"), strings.EqualFold(key, "supported_engines"),
		strings.EqualFold(key, "source") && strings.EqualFold(strings.TrimSpace(value), "ollama-manifest"),
		strings.EqualFold(key, "format") && strings.EqualFold(strings.TrimSpace(value), models.EngineOllama):
		f.declared = true
	case strings.EqualFold(key, "id"):
		f.id = true
	case strings.EqualFold(key, "name"):
		f.name = true
	case strings.EqualFold(key, "format"):
		f.format = true
	case strings.EqualFold(key, "memory"):
		f.memory = true
	}
}

func (f modelFields) isSpec() bool {
	return f.declared || (f.id && f.name && f.format && f.memory)
}

func decodeModelDocument(content []byte, spec *models.ModelSpec) (bool, error) {
	content = modelDocumentStart(content)
	if json.Valid(content) {
		// Observe every top-level key before binding. A later duplicate
		// must not hide a declaration. ModelSpec rejects ambiguity in
		// declared documents without imposing its schema on other data.
		var fields modelFields
		dec := json.NewDecoder(bytes.NewReader(content))
		dec.UseNumber()
		if first, err := dec.Token(); err != nil || first != json.Delim('{') {
			return false, err
		}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return false, err
			}
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return false, err
			}
			var value string
			if len(raw) > 0 && raw[0] == '"' {
				if err := json.Unmarshal(raw, &value); err != nil {
					return false, err
				}
			}
			fields.observe(key.(string), value)
		}
		if !fields.isSpec() {
			return false, nil
		}
		// Never reinterpret JSON type errors using YAML coercion.
		return true, json.Unmarshal(content, spec)
	}
	return decodeYAMLModelDocument(content, spec)
}

// Inspect only the top-level mapping and its merged defaults. Unrelated
// archives can use complex YAML keys that cannot bind to a Go string.
// Walk each node once even when anchors refer to the same mapping.
func declaresYAMLModel(root *yaml.Node) (bool, error) {
	var fields modelFields
	seen := make(map[*yaml.Node]bool)
	pending := []*yaml.Node{root}
	for len(pending) != 0 {
		n := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if n.Kind == yaml.AliasNode {
			n = n.Alias
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		if n.Kind == yaml.SequenceNode {
			pending = append(pending, n.Content...)
			continue
		}
		if n.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if key.ShortTag() == "!!merge" {
				pending = append(pending, value)
				continue
			}
			if key.Kind == yaml.AliasNode {
				key = key.Alias
			}
			if key.Kind != yaml.ScalarNode {
				continue
			}
			var name, text string
			if err := key.Decode(&name); err != nil {
				return false, err
			}
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			if value.Kind == yaml.ScalarNode {
				// Decode encoded scalars exactly as the typed spec would.
				if err := value.Decode(&text); err != nil {
					return false, err
				}
			}
			fields.observe(name, text)
		}
	}
	return fields.isSpec(), nil
}

// The typed decoder builds a map keyed by merged fields. Only scalar
// keys are valid in a model document, including in nested declarations.
func scalarModelKeys(n *yaml.Node) bool {
	for i, child := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 {
			key := child
			if key.Kind == yaml.AliasNode {
				key = key.Alias
			}
			if key.Kind != yaml.ScalarNode {
				return false
			}
		}
		// Visit each definition once. Alias targets are already in the tree.
		if !scalarModelKeys(child) {
			return false
		}
	}
	return true
}

func decodeYAMLModelDocument(content []byte, spec *models.ModelSpec) (bool, error) {
	dec := yaml.NewDecoder(bytes.NewReader(content))
	var count int
	var declared bool
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if err == io.EOF {
			return declared, nil
		}
		if err != nil {
			// A syntax error cannot reliably reveal which keys existed,
			// especially with escaped names or a truncated last field.
			// Punctuation in a non-text payload after a binary prefix
			// does not declare a spec. Keep damaged text declarations.
			// A tar header can consist entirely of UTF-8 and NUL padding.
			// YAML also accepts UTF-16 text with a byte order mark.
			wide := wideTextBOM(content)
			if nul := bytes.IndexByte(content, 0); !declared && !wide && nul >= 0 && !bytes.ContainsAny(content[:nul], "{[:") {
				return false, nil
			}
			if declared || wide || bytes.ContainsAny(content, "{[:") {
				return false, fmt.Errorf("malformed model document")
			}
			return false, nil
		}
		count++
		if declared {
			return false, fmt.Errorf("expected a single model spec")
		}
		if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
			continue
		}
		isSpec, err := declaresYAMLModel(doc.Content[0])
		if err != nil {
			return false, err
		}
		if !isSpec {
			continue
		}
		if !scalarModelKeys(&doc) {
			return false, fmt.Errorf("expected scalar model spec keys")
		}
		var entries map[string]yaml.Node
		if err := doc.Decode(&entries); err != nil {
			return false, err
		}
		if count != 1 {
			return false, fmt.Errorf("expected a single model spec")
		}
		// YAML uses case-sensitive matching, even in JSON-shaped documents.
		for key, value := range entries {
			for _, name := range []string{"weights_path", "format", "source", "supported_engines"} {
				if key != name && strings.EqualFold(key, name) {
					return false, fmt.Errorf("expected model spec field %q", name)
				}
			}
			if key != "supported_engines" {
				continue
			}
			if value.Kind == yaml.AliasNode {
				value = *value.Alias
			}
			if value.Kind != yaml.SequenceNode || value.ShortTag() != "!!seq" {
				return false, fmt.Errorf("supported_engines must be a list")
			}
			// yaml.v3 silently drops nulls when binding to []string.
			for _, item := range value.Content {
				if item.Kind == yaml.AliasNode {
					item = item.Alias
				}
				if item == nil || item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" {
					return false, fmt.Errorf("supported_engines must contain only strings")
				}
			}
		}
		if err := doc.Decode(spec); err != nil {
			return false, err
		}
		declared = true
	}
}

// Command-supplied paths can be spelled directly or nested in a local
// document. Apply the same checks before inventory in either case.
func checkSuppliedWeights(format models.ModelFormat, source, weights string) error {
	if err := models.CheckNativeWeights(format, source, weights); err != nil {
		return err
	}
	if weights != "" {
		return checkLocalModelPath(weights)
	}
	return nil
}

// Inspect each local symlink target with its remaining suffix. Checking
// only the final destination loses intermediate manifest paths when the
// store itself is a symlink. Never substitute a local path on the target.
func checkLocalModelPath(input string) error {
	if err := models.CheckModelInputPath(input); err != nil {
		return err
	}
	if !filepath.IsAbs(input) {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		input = wd + string(os.PathSeparator) + input
	}
	// Match the traversal bound in filepath.EvalSymlinks. Resolve one
	// component at a time so a parent after a link uses its physical path.
	const maxLinks = 255
	// A second alias below a relocated store can expose the manifest
	// directory after the first expansion has lost the logical prefix.
	var stores []os.FileInfo
	sep := string(os.PathSeparator)
	for links := 0; links <= maxLinks; links++ {
		if err := models.CheckModelInputPath(input); err != nil {
			return err
		}
		parent := filepath.VolumeName(input) + sep
		rest := strings.TrimPrefix(input, parent)
		for {
			part, tail, more := strings.Cut(rest, sep)
			next := filepath.Join(parent, part)
			info, err := os.Lstat(next)
			if err != nil {
				// A remote weights path need not exist on this machine.
				return nil
			}
			if part == ".ollama" {
				if store, err := os.Stat(filepath.Join(next, "models", "manifests")); err == nil && store.IsDir() {
					stores = append(stores, store)
				}
			}
			for _, store := range stores {
				if os.SameFile(info, store) {
					return fmt.Errorf("archived Ollama manifests cannot be used by llama-server")
				}
			}
			if info.Mode()&os.ModeSymlink != 0 {
				dest, err := os.Readlink(next)
				if err != nil {
					return err
				}
				if !filepath.IsAbs(dest) {
					dest = parent + sep + dest
				}
				input = dest
				if more {
					input += sep + tail
				}
				break
			}
			if !more {
				return nil
			}
			parent, rest = next, tail
		}
	}
	return fmt.Errorf("too many symlinks in local model input")
}

type modelPlanInput struct {
	raw  string
	file os.FileInfo
	spec *models.ModelSpec
}

// Inspect once before discovery. A local spec may be in a parent
// directory. Only the weights are forwarded to another machine.
func inspectModelInput(input string) (modelPlanInput, error) {
	m := modelPlanInput{raw: input}
	if input == "" {
		return m, fmt.Errorf("model spec or weights path is required")
	}
	if err := checkLocalModelPath(input); err != nil {
		return m, err
	}
	fi, err := os.Stat(input)
	if err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTDIR) {
		return m, fmt.Errorf("inspect local model input: %w", err)
	}
	if err == nil && fi.Mode().IsRegular() {
		m.file = fi
		spec, err := localModelSpec(input)
		if err != nil {
			return m, err
		}
		if spec != nil {
			m.spec = spec
			return m, checkSuppliedWeights(spec.Format, spec.Source, spec.WeightsPath)
		}
	}
	return m, models.CheckNativeWeights("", "", input)
}

func (m modelPlanInput) resolve(nodes []models.NodeFacts) (models.ModelSpec, error) {
	if m.spec != nil {
		return *m.spec, nil
	}
	input, local := m.raw, m.file != nil
	if len(nodes) > 0 {
		w, ambiguous := lookupModelWeight(input, nodes, local)
		// Exact files precede resident names. Never let a name-only disk
		// match silently change the runtime of an Ollama resident.
		if !local && (w == nil || path.Clean(w.Path) != path.Clean(input)) {
			res, err := lookupModelResident(input, nodes)
			if err != nil {
				return models.ModelSpec{}, err
			}
			if res != nil && (w == nil || strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)) {
				return residentModelSpec(*res), nil
			}
		}
		if ambiguous {
			return models.ModelSpec{}, fmt.Errorf("ambiguous native weights for %q, supply an explicit weights path or spec", input)
		}
		if w != nil {
			if models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil {
				if err := checkLocalModelPath(w.Path); err != nil {
					return models.ModelSpec{}, err
				}
				if conflictingNativeWeight(*w, nodes) {
					return models.ModelSpec{}, fmt.Errorf("conflicting native inventory at %q, specify a distinct path, target or format", w.Path)
				}
			}
			return models.ModelSpecFromDiskWeight(*w), nil
		}
	}
	if local {
		return models.ModelSpecFromPath(input, m.file.Size()), nil
	}

	// Preserve the estimate for an unobserved file.
	base := filepath.Base(input)
	ext := strings.ToLower(filepath.Ext(base))
	if ext == ".gguf" || ext == ".safetensors" || strings.Contains(input, "/") {
		name := strings.TrimSuffix(base, ext)
		spec := models.ModelSpecFromPath(input, 2048*1024*1024)
		spec.Name = name
		return spec, nil
	}

	return models.ModelSpec{}, fmt.Errorf("unable to resolve model spec or weights for %q (not found in local filesystem or cluster disk weights)", input)
}
