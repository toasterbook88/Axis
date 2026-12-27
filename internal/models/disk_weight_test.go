package models

import (
	"encoding/json"
	"testing"
)

func TestRunnableDiskWeightsDropsUnknownBundles(t *testing.T) {
	ws := []DiskWeight{{Name: "a", Format: "gguf", Kind: "model"}, {Name: "b", Format: "coreml", Kind: "unknown"}, {Name: "c", Format: "safetensors"}}
	got := RunnableDiskWeights(ws)
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "c" {
		t.Fatalf("got %+v", got)
	}
}

func TestNativeInventoryPreservesDistinctPaths(t *testing.T) {
	bad := DiskWeight{Name: "item", Path: "/weights/store-\xff/item.gguf", Format: "gguf", Kind: "model", Bytes: 233}
	good := bad
	good.Path = "/weights/store-\ufffd/item.gguf"
	raw, err := json.Marshal([]DiskWeight{bad, good})
	if err != nil {
		t.Fatal(err)
	}
	var got []DiskWeight
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || bad.Runnable() || got[0].Runnable() || got[0].Path == good.Path || got[0].Bytes != bad.Bytes || !got[1].Runnable() || got[1] != good {
		t.Fatalf("lossy inventory: %s", raw)
	}
}

func TestNativeInventoryRejectsLossyWire(t *testing.T) {
	for _, field := range []string{"path", "name"} {
		for _, bad := range []string{"\xff", `\ud800`, `\udcff`} {
			raw := []byte(`{"` + field + `":"item-` + bad + `.gguf"}`)
			var row DiskWeight
			if err := json.Unmarshal(raw, &row); err != nil || row.Runnable() || row.Kind != "unknown" || row.Name == "item-\ufffd.gguf" || row.Path == "item-\ufffd.gguf" {
				t.Errorf("accepted lossy %s: %q", field, bad)
			}
		}
	}
}

func TestNativeInventoryFieldCollisions(t *testing.T) {
	for _, pair := range [][2]string{
		{`"source":"ollama-manifest"`, `"Source":"find"`},
		{`"format":"ollama"`, `"format":"gguf"`},
		{`"path":"/archive/.ollama/models/manifests/registry/fixture"`, `"P\u0061th":"/weights/demo.gguf"`},
		{`"runtime":"ollama"`, `"Runtime":"llama.cpp"`},
	} {
		for _, fields := range []string{pair[0] + "," + pair[1], pair[1] + "," + pair[0]} {
			var dst any = new(DiskWeight)
			if pair[0] == `"runtime":"ollama"` {
				dst = new(ResidentModel)
			}
			if err := json.Unmarshal([]byte("{"+fields+"}"), dst); err == nil {
				t.Errorf("ambiguous %T identity accepted: %s", dst, fields)
			}
		}
	}
	var row DiskWeight
	if err := json.Unmarshal([]byte(`{"path":"ok.gguf","extra":{"Path":3,"path":4}}`), &row); err != nil || !row.Runnable() {
		t.Errorf("extension interfered with a valid row: %v", err)
	}
}
