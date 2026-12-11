package agent

import (
	"io"
	"sync"
	"testing"
)

// The console's startup goroutine and /model switch backends while a turn may
// be building subagents. Run under -race; an unguarded read of the model name
// is reported as a data race.
func TestModelSwitchConcurrentWithChildBuild(t *testing.T) {
	a := New(Config{
		Backend:     noopChatBackend{},
		MaxTurns:    1,
		MaxTokens:   200,
		Output:      io.Discard,
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	const iterations = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			a.SetBackend(a.Backend(), BackendLocal, 0, []string{"model-a", "model-b"}[i%2])
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if child := a.buildChildAgent(childSpec{MaxTurns: 1}); child == nil {
				t.Error("nil child")
				return
			}
		}
	}()
	wg.Wait()
}
