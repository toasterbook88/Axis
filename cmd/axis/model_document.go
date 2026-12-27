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
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/toasterbook88/axis/internal/models"
)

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

// Decode wide text before deciding whether it is JSON or YAML. JSON
// treats a literal next-line character as filename data, while YAML
// folds it into a space. Never replace a broken surrogate with U+FFFD.
func modelUTF16(data []byte) ([]byte, error) {
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 0xfe {
		order = binary.BigEndian
	}
	data = data[2:]
	if len(data)%2 != 0 {
		return nil, fmt.Errorf("truncated UTF-16 model document")
	}
	var out bytes.Buffer
	for len(data) > 0 {
		r := rune(order.Uint16(data))
		data = data[2:]
		if utf16.IsSurrogate(r) {
			if len(data) < 2 {
				return nil, fmt.Errorf("truncated UTF-16 surrogate pair")
			}
			r = utf16.DecodeRune(r, rune(order.Uint16(data)))
			if r == utf8.RuneError {
				return nil, fmt.Errorf("invalid UTF-16 surrogate pair")
			}
			data = data[2:]
		}
		if r == 0 {
			return nil, fmt.Errorf("unexpected NUL in model document")
		}
		out.WriteRune(r)
	}
	return modelDocumentStart(out.Bytes()), nil
}

// Check frame signatures before interpreting any container metadata as
// punctuation. No archive member or compressed payload needs decoding.
func archiveHeader(header []byte) bool {
	for _, magic := range []string{
		"\x1f\x8b\x08", "PK\x03\x04", "PK\x05\x06", // gzip and ZIP
		"\xfd7zXZ\x00", "7z\xbc\xaf\x27\x1c", "Rar!\x1a\x07", // XZ, 7-Zip and RAR
		"\x28\xb5\x2f\xfd", "\x04\x22\x4d\x18", // Zstandard and LZ4
	} {
		if bytes.HasPrefix(header, []byte(magic)) {
			return true
		}
	}
	if len(header) >= 10 && string(header[:3]) == "BZh" && header[3] >= '1' && header[3] <= '9' {
		block := string(header[4:10])
		// The block marker is printable and can be a YAML key.
		return block == "\x17\x72\x45\x38\x50\x90" ||
			(block == "1AY&SY" && binarySample(header[10:]))
	}
	if arHeader(header) && binarySample(header) {
		return true
	}
	if len(header) != 512 || bytes.IndexByte(header, 0) < 0 {
		return false
	}
	// Interpret just the first tar block. PAX and GNU extended
	// headers require a following block, which we do not read.
	member, err := tar.NewReader(bytes.NewReader(header)).Next()
	return member != nil || (errors.Is(err, io.ErrUnexpectedEOF) && string(header[257:262]) == "ustar")
}

// A printable ar member header can also be a YAML tag and a comment.
// Text still goes through the normal decoder before archive fallback.
func arHeader(b []byte) bool {
	if len(b) < 68 || (string(b[:8]) != "!<arch>\n" && string(b[:8]) != "!<thin>\n") ||
		b[66] != 0x60 || b[67] != '\n' || bytes.ContainsAny(b[8:66], "\r\n\x00") {
		return false
	}
	// Timestamp, owner, group and mode may be blank on special members.
	for _, field := range [][]byte{b[24:36], b[36:42], b[42:48], b[48:56]} {
		if len(bytes.Trim(field, "0123456789 ")) != 0 {
			return false
		}
	}
	_, err := strconv.ParseUint(strings.TrimSpace(string(b[56:66])), 10, 64)
	return err == nil
}

func cpioHeader(b []byte, r io.Reader) bool {
	if len(b) < 76 {
		return false
	}
	var start, end, offset, base int
	switch string(b[:6]) {
	case "070701", "070702": // newc, crc
		start, end, offset, base = 94, 102, 110, 16
	case "070707": // odc
		start, end, offset, base = 59, 65, 76, 8
	default:
		return false
	}
	if len(b) < offset {
		return false
	}
	digits := "01234567"
	if base == 16 {
		digits += "89abcdefABCDEF"
	}
	if len(bytes.Trim(b[6:offset], digits)) != 0 {
		return false
	}
	size, err := strconv.ParseUint(string(b[start:end]), base, 32)
	if err != nil || size <= 1 {
		return false
	}
	last := int64(offset) + int64(size) - 1
	if last < int64(len(b)) {
		return b[last] == 0
	}
	// For a long name, inspect just its terminator. A claimed size
	// never controls an allocation or a sequential read.
	at, ok := r.(io.ReaderAt)
	if !ok {
		return false
	}
	var endByte [1]byte
	n, err := at.ReadAt(endByte[:], last)
	return n == 1 && err == nil && endByte[0] == 0
}

// A partial rune at the end of a bounded peek is not binary evidence.
func binarySample(sample []byte) bool {
	for utf8.FullRune(sample) {
		r, n := utf8.DecodeRune(sample)
		if (r == utf8.RuneError && n == 1) || (r < ' ' && r != '\t' && r != '\r' && r != '\n') {
			return true
		}
		sample = sample[n:]
	}
	return false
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
	if archiveHeader(header) || cpioHeader(header, r) {
		return nil, nil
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
	wide := wideTextBOM(content)
	if wide {
		var err error
		content, err = modelUTF16(content)
		if err != nil {
			return false, err
		}
	}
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
	return decodeYAMLModelDocument(content, spec, wide)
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
			// ShortTag follows aliases, but yaml.v3 only merges a
			// literal key. Do not let the typed decoder silently drop
			// fields the declaration pass obtained from a merge.
			if key.ShortTag() == "!!merge" && (child.Kind != yaml.ScalarNode || key.Value != "<<") {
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

func decodeYAMLModelDocument(content []byte, spec *models.ModelSpec, wide bool) (bool, error) {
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
			if count == 0 && (arHeader(content) || cpioHeader(content, nil)) {
				return false, nil
			}
			// A syntax error cannot reliably reveal which keys existed,
			// especially with escaped names or a truncated last field.
			// Punctuation in a non-text payload after a binary prefix
			// does not declare a spec. Keep damaged text declarations.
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
		// A YAML document marker can wrap JSON-shaped data. Require
		// the escaped YAML form rather than silently folding a filename.
		// Block YAML exported by yaml.v3 can use indented line and
		// paragraph separators in single-quoted scalars. In a flow map,
		// the same indentation could instead be part of a JSON path.
		if bytes.Contains(content, []byte("\u0085")) ||
			(doc.Content[0].Style&yaml.FlowStyle != 0 && bytes.ContainsAny(content, "\u2028\u2029")) {
			return false, fmt.Errorf("escape line breaks in a YAML model document")
		}
		if !scalarModelKeys(&doc) {
			return false, fmt.Errorf("expected scalar model spec keys and literal merge keys")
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
