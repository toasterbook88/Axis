package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

func TestNativeCompressedHeadersKeepInventory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "model.gguf")
	row := models.DiskWeight{Path: file, Name: "model", Format: "gguf", Bytes: 1 << 30}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", dir, row)}}
	// Real header prefixes with syntax punctuation in frame sizes or
	// checksums. These files need no decompressor or inference runtime.
	for _, prefix := range []string{
		"BZh91AY&SY\xb2{\x73\x3f\x00\x00",
		"\x28\xb5\x2f\xfd\x24:\x3d\x01\x00",
		"\x04\x22\x4d\x18\x6c\x40:\x00\x00",
		"\xfd7zXZ\x00\x00\x04",
	} {
		if err := os.WriteFile(file, []byte(prefix+"{"), 0600); err != nil {
			t.Fatal(err)
		}
		spec, err := resolveModelSpec(file, snap)
		if err != nil || spec.Memory.WeightSizeMB != 1024 {
			t.Errorf("archive %x: %v %v", prefix, spec.Memory.WeightSizeMB, err)
		}
	}
}

func TestNativeMemberHeaders(t *testing.T) {
	ar := "!<arch>\n" + "config.json/    " + strings.Repeat(" ", 32) + "2         \x60\n{}"
	cpio := "070701" + strings.Repeat("0", 88) + "0000000d00000000alpha:latest\x00"
	long := "070701" + strings.Repeat("0", 88) + "0000020100000000" + strings.Repeat("a", 512) + "\x00"
	if data, err := readSpecContent(strings.NewReader(long)); err != nil || data != nil {
		t.Fatalf("long cpio member name: %v", err)
	}
	for _, input := range []string{ar, cpio} {
		data, err := readSpecContent(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := decodeModelDocument(data, new(models.ModelSpec)); err != nil || ok {
			t.Errorf("archive %q treated as a document: %v", input[:6], err)
		}
	}
	// Even a complete first member header can be valid YAML.
	comment := "#" + strings.Repeat(" ", 47) + "1         \x60\n"
	for _, prefix := range []string{"!<arch>\n", "!<arch>\n" + comment, "!<thin>\n" + comment, "070701: extension\n"} {
		input := prefix + "supported_engines: []\nweights_path: /weights/demo.gguf\nformat: gguf\n"
		data, err := readSpecContent(strings.NewReader(input))
		if err != nil || string(data) != input {
			t.Fatalf("lost text beginning with %q: %v", prefix, err)
		}
		var spec models.ModelSpec
		if ok, err := decodeModelDocument(data, &spec); err != nil || !ok || spec.CheckNativeWeights() == nil {
			t.Errorf("lost restriction after %q: %v", prefix, err)
		}
	}
}

func TestNativeLiteralMergeKey(t *testing.T) {
	for _, key := range []string{"<<", "*merge ", "*tagged ", "!!merge different"} {
		doc := "label: &merge <<\ntagged: &tagged !!merge '<<'\n" +
			"defaults: &defaults {supported_engines: []}\n" + key + ": *defaults\n" +
			"id: x\nname: demo\nformat: gguf\nmemory: {weight_size_mb: 4}\nweights_path: /weights/demo.gguf\n"
		var spec models.ModelSpec
		ok, err := decodeModelDocument([]byte(doc), &spec)
		if key == "<<" && err != nil {
			t.Fatalf("literal merge: %v", err)
		}
		if err == nil && (!ok || spec.CheckNativeWeights() == nil) {
			t.Errorf("lost restriction under merge key %q", key)
		}
	}
}

func TestNativeTextWithArchivePrefix(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "input.gguf")
	row := models.DiskWeight{Path: file, Name: "model", Format: "gguf", Bytes: 1 << 30}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", dir, row)}}
	doc := "BZh91AY&SY: metadata\nid: x\nname: demo\nformat: gguf\n" +
		"memory: {weight_size_mb: 4}\nweights_path: /weights/model.gguf\nsupported_engines: []\n"
	if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	spec, err := resolveModelSpec(file, snap)
	if err != nil || spec.CheckNativeWeights() == nil {
		t.Fatalf("lost declared engine restriction: %+v, %v", spec, err)
	}
	if binarySample([]byte("text\xe2\x80")) {
		t.Fatal("partial UTF-8 rune classified as binary")
	}
}

func TestNativeWrappedJSONFilename(t *testing.T) {
	for _, sep := range []string{"\u0085", "\u2028", "\u2029"} {
		want := "/weights/a" + sep + " b.gguf"
		doc := "{\"weights_path\":\"" + want + "\"}"
		for _, prefix := range []string{"", "---\n", "# header\n"} {
			var spec models.ModelSpec
			ok, err := decodeModelDocument([]byte(prefix+doc), &spec)
			if prefix == "" && err != nil || err == nil && (!ok || spec.WeightsPath != want) {
				t.Errorf("prefix %q path %q: got %q, %v", prefix, want, spec.WeightsPath, err)
			}
		}
	}
}

func TestNativeWideJSONFilename(t *testing.T) {
	dir := t.TempDir()
	want := filepath.Join(dir, "a\u0085b-𐀀.gguf")
	other := filepath.Join(dir, "a b-𐀀.gguf")
	for _, name := range []string{want, other} {
		if err := os.WriteFile(name, []byte("GGUF"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	snap := testSnap()
	snap.Nodes[0].Resources.Volumes[0].Mount = dir
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	input, err := json.Marshal(models.ModelSpecFromPath(want, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range []binary.AppendByteOrder{nil, binary.LittleEndian, binary.BigEndian} {
		doc := input
		if order != nil {
			doc = order.AppendUint16(nil, 0xfeff)
			for _, v := range utf16.Encode([]rune(string(input))) {
				doc = order.AppendUint16(doc, v)
			}
		}
		file := filepath.Join(dir, "spec.json")
		profile := filepath.Join(t.TempDir(), "saved.json")
		if err := os.WriteFile(file, doc, 0600); err != nil {
			t.Fatal(err)
		}
		plan := modelPlanCmd()
		plan.SetOut(&bytes.Buffer{})
		plan.SetErr(&bytes.Buffer{})
		plan.SetArgs([]string{file, "--port", "12345", "--write-profile", profile})
		if err := plan.Execute(); err != nil {
			t.Fatal(err)
		}
		start := modelStartCmd()
		start.SetOut(&bytes.Buffer{})
		if err := start.Flags().Set("from-plan", profile); err != nil {
			t.Fatal(err)
		}
		runner := &fakeModelRunner{startErr: os.ErrInvalid}
		_ = runModelStart(t.Context(), start, "", "", 0, runner)
		if len(runner.started) != 1 || len(runner.started[0]) < 3 || runner.started[0][2] != want {
			t.Fatalf("byte order %v sent %q, expected path %q", order, runner.started, want)
		}
	}
}

func TestNativeMalformedWideText(t *testing.T) {
	for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, bad := range [][]uint16{{0xd800}, {0xdc00, 'A'}, {0xd800, 'A'}, {0}} {
			data := order.AppendUint16(nil, 0xfeff)
			for _, u := range bad {
				data = order.AppendUint16(data, u)
			}
			var spec models.ModelSpec
			if _, err := decodeModelDocument(data, &spec); err == nil {
				t.Errorf("accepted %v %x", order, bad)
			}
		}
		if _, err := decodeModelDocument(append(order.AppendUint16(nil, 0xfeff), 'x'), &models.ModelSpec{}); err == nil {
			t.Error("accepted a partial UTF-16 code unit")
		}
	}
}
