package facts

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

func TestSystemdWeightUsesResolvedVolume(t *testing.T) {
	local, network := t.TempDir(), t.TempDir()
	weight := filepath.Join(network, "remote.gguf")
	writeFile(t, weight, []byte("GGUF test model"))
	alias := filepath.Join(local, "alias.gguf")
	if err := os.Symlink(weight, alias); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(local, ".config", "systemd", "user", "weight.service"),
		[]byte("[Service]\nExecStart=/usr/bin/llama-server -m "+alias+"\n"))
	network, err := filepath.EvalSymlinks(network)
	if err != nil {
		t.Fatal(err)
	}
	weight = filepath.Join(network, "remote.gguf")
	var names []models.DiskWeight
	scanSystemdUnits(local, []models.Volume{{Mount: local, Kind: "local"}, {Mount: network, Kind: "network"}}, 1,
		func(observation models.DiskWeight) {
			if observation.Path == alias || observation.Path == weight {
				names = append(names, observation)
			}
		})
	if len(names) != 1 || names[0].Path != weight || names[0].Volume != network {
		t.Fatalf("inventory = %+v, want the actual weight on its network volume", names)
	}
}
