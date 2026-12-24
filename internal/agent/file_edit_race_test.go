package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/toasterbook88/axis/internal/chat"
)

// Two edits to one file in one model reply must both land.
func TestParallelEditsToOneFileAllApply(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "f.txt")
	a := New(Config{Model: "fake", Autonomy: AutonomyEdit, Confirm: func(string, string, int) ConfirmResult { return ConfirmYes }})
	for round := range 100 {
		if err := os.WriteFile(path, []byte("AAA\n"+strings.Repeat("x\n", 2000)+"BBB\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, edit := range [][2]string{{"AAA", "aaa"}, {"BBB", "bbb"}} {
			wg.Go(func() {
				var call chat.ToolCall
				call.Function.Name = "edit_file"
				call.Function.Arguments, _ = json.Marshal(map[string]string{"path": "f.txt", "target_content": edit[0], "replacement_content": edit[1]})
				_, errs[i] = a.dispatchToolCall(t.Context(), call)
			})
		}
		wg.Wait()
		got, err := os.ReadFile(path)
		if err != nil || errs[0] != nil || errs[1] != nil || !strings.Contains(string(got), "aaa") || !strings.Contains(string(got), "bbb") {
			t.Fatalf("round %d: errors %v %v, both edits present: %v", round, errs, err, strings.Contains(string(got), "aaa") && strings.Contains(string(got), "bbb"))
		}
	}
}
