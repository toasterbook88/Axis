package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/toasterbook88/axis/internal/models"
)

// Prefer the exact path, then a model name, then a bare filename. Within
// a match class a native row takes precedence over an archived manifest.
func lookupModelWeight(input string, nodes []models.NodeFacts, local bool) *models.DiskWeight {
	clean := path.Clean(input)
	bare := !strings.Contains(input, "/")
	var best *models.DiskWeight
	bestRank := 0
	bestNative := false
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
			case strings.EqualFold(w.Name, input):
				rank = 2
			case bare && strings.EqualFold(path.Base(w.Path), input):
				rank = 1
			default:
				continue
			}
			native := models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil
			// A qualified Ollama name may contain a slash. Never turn an
			// explicit path into a different native file via a name match.
			if !bare && rank == 2 && (native || w.Name != input) {
				continue
			}
			if rank > bestRank || (rank == bestRank && native && !bestNative) {
				best, bestRank, bestNative = w, rank, native
			}
		}
	}
	return best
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
			if res.Name != input && !(bare && strings.EqualFold(res.Name, input)) {
				continue
			}
			hasOllama = hasOllama || strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)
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

// A GGUF version or the high bytes of a SafeTensors header length
// contain NUL. A text spec may have any filename, even a weights suffix.
func readSpecContent(r io.Reader) ([]byte, error) {
	reader := bufio.NewReader(r)
	header, _ := reader.Peek(8)
	if len(header) == 8 && ((header[6] == 0 && header[7] == 0) ||
		(bytes.HasPrefix(header, []byte("GGUF")) && bytes.IndexByte(header, 0) >= 0)) {
		return nil, nil
	}
	return io.ReadAll(reader)
}

func localModelSpec(input string) (*models.ModelSpec, error) {
	file, err := os.Open(input)
	if err != nil {
		return nil, nil
	}
	defer file.Close()
	content, err := readSpecContent(file)
	if err != nil || len(content) == 0 {
		return nil, nil
	}
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	var spec models.ModelSpec
	if json.Valid(content) {
		// Never retry a JSON object as YAML. YAML coercion and
		// different field matching could drop an engine restriction.
		if bytes.TrimSpace(content)[0] != '{' {
			return nil, nil
		}
		if err := json.Unmarshal(content, &spec); err != nil {
			return nil, fmt.Errorf("invalid model spec: %w", err)
		}
	} else {
		var doc yaml.Node
		dec := yaml.NewDecoder(bytes.NewReader(content))
		if dec.Decode(&doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
			return nil, nil
		}
		if err := checkSpecKeys(doc.Content[0]); err != nil {
			return nil, err
		}
		if err := doc.Decode(&spec); err != nil {
			return nil, fmt.Errorf("invalid model spec: %w", err)
		}
		if dec.Decode(&doc) != io.EOF {
			return nil, fmt.Errorf("expected a single model spec")
		}
	}
	err = spec.Validate()
	if err == nil {
		return &spec, nil
	}
	// Other local files can still be resolved through disk inventory.
	if spec.Schema == "axis.model-spec/v1" || spec.WeightsPath != "" || spec.SupportedEngines != nil {
		return nil, fmt.Errorf("invalid model spec: %w", err)
	}
	return nil, nil
}

// A YAML document marker or comment can make JSON-shaped input reach
// the case-sensitive YAML decoder. Require unambiguous launch fields.
func checkSpecKeys(root *yaml.Node) error {
	// Inspect the effective fields, including aliases and merged defaults.
	var fields map[string]yaml.Node
	if err := root.Decode(&fields); err != nil {
		return err
	}
	for key, value := range fields {
		for _, name := range []string{"weights_path", "format", "source", "supported_engines"} {
			if key != name && strings.EqualFold(key, name) {
				return fmt.Errorf("expected model spec field %q", name)
			}
		}
		if value.Kind == yaml.AliasNode && value.Alias != nil {
			value = *value.Alias
		}
		if key == "supported_engines" && value.Kind != yaml.SequenceNode {
			return fmt.Errorf("supported_engines must be a list")
		}
	}
	return nil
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
	if fi, err := os.Stat(input); err == nil && fi.Mode().IsRegular() {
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

func (m modelPlanInput) resolve(snap *models.ClusterSnapshot) (models.ModelSpec, error) {
	if m.spec != nil {
		return *m.spec, nil
	}
	input, local := m.raw, m.file != nil
	if snap != nil {
		w := lookupModelWeight(input, snap.Nodes, local)
		// Exact files precede resident names. Never let a name-only disk
		// match silently change the runtime of an Ollama resident.
		if !local && (w == nil || path.Clean(w.Path) != path.Clean(input)) {
			res, err := lookupModelResident(input, snap.Nodes)
			if err != nil {
				return models.ModelSpec{}, err
			}
			if res != nil && (w == nil || strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)) {
				return residentModelSpec(*res), nil
			}
		}
		if w != nil {
			if models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil {
				if err := checkLocalModelPath(w.Path); err != nil {
					return models.ModelSpec{}, err
				}
				if conflictingNativeWeight(*w, snap.Nodes) {
					return models.ModelSpec{}, fmt.Errorf("conflicting native inventory at %q, supply an explicit model spec", w.Path)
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
