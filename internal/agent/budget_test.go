package agent

import (
	"io"
	"strings"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/chat"
	"testing"
)

// Test helpers that read the current backend's budget state; production
// code passes the state a round captured with its backend instead.

func curBudget(a *Agent) budgetState {
	_, _, bud, _ := a.backendState()
	return bud
}

func (a *Agent) estimateFactor() float64 { return factorOf(curBudget(a)) }

func (a *Agent) estimate(r roundRequest) int { return estimateWith(r, a.estimateFactor()) }

func newBudgetAgent(maxTokens, window int) *Agent {
	return New(Config{
		Backend:       noopChatBackend{},
		MaxTurns:      1,
		MaxTokens:     maxTokens,
		ContextWindow: window,
		Output:        io.Discard,
		ToolContext:   NewToolContext(&RuntimeView{}, nil),
	})
}

func TestBudgetUsesSmallestKnownWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxTokens int
		window    int
		learned   int
		wantB     int
		wantU     int
	}{
		{"no window", 32768, 0, 0, 32768, 28672},
		{"target window below max", 32768, 16384, 0, 16384, 14336},
		{"max below target window", 8192, 32768, 0, 8192, 7168},
		{"learned below target", 32768, 32768, 20000, 20000, 17500},
		{"learned without target", 65536, 0, 32768, 32768, 28672},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newBudgetAgent(tc.maxTokens, tc.window)
			if tc.learned > 0 {
				a.learnWindow(a.backendGeneration(), tc.learned)
			}
			b, u := a.budget()
			if b != tc.wantB || u != tc.wantU {
				t.Fatalf("budget = (%d, %d), want (%d, %d)", b, u, tc.wantB, tc.wantU)
			}
		})
	}
}

func TestFollowModelWindowTracksTheServedWindow(t *testing.T) {
	a := New(Config{
		Backend:           noopChatBackend{},
		MaxTurns:          1,
		MaxTokens:         32768,
		ContextWindow:     131072,
		FollowModelWindow: true,
		Output:            io.Discard,
		ToolContext:       NewToolContext(&RuntimeView{}, nil),
	})
	b, u := a.budget()
	if b != 131072 || u != 131072-4096 {
		t.Fatalf("budget = (%d, %d), want (131072, %d)", b, u, 131072-4096)
	}
	a.SetBackend(noopChatBackend{}, BackendLocal, 8192, a.Model())
	if b, _ = a.budget(); b != 8192 {
		t.Fatalf("after switch B = %d, want 8192", b)
	}
	a.SetBackend(noopChatBackend{}, BackendLocal, 65536, a.Model())
	if b, _ = a.budget(); b != 65536 {
		t.Fatalf("after larger switch B = %d, want 65536", b)
	}
}

func TestExplicitMaxTokensStaysACeiling(t *testing.T) {
	a := newBudgetAgent(8192, 131072)
	if b, _ := a.budget(); b != 8192 {
		t.Fatalf("B = %d, want the explicit ceiling 8192", b)
	}
}

func TestLearnedWindowNeverRises(t *testing.T) {
	a := newBudgetAgent(65536, 0)
	gen := a.backendGeneration()
	a.learnWindow(gen, 20000)
	a.learnWindow(gen, 40000)
	if b, _ := a.budget(); b != 20000 {
		t.Fatalf("B = %d, want 20000", b)
	}
}

// An overflow from a backend that was switched away mid-round teaches the
// new backend nothing.
func TestLearnedWindowIgnoresOldBackend(t *testing.T) {
	a := newBudgetAgent(65536, 0)
	old := a.backendGeneration()
	a.SetBackend(noopChatBackend{}, BackendLocal, 0, a.Model())
	a.learnWindow(old, 8192)
	if b, _ := a.budget(); b != 65536 {
		t.Fatalf("B = %d, want 65536", b)
	}
}

func TestSetBackendResetsLearnedState(t *testing.T) {
	a := newBudgetAgent(65536, 0)
	gen := a.backendGeneration()
	a.learnWindow(gen, 20000)
	a.learnFactor(gen, 1.5)
	a.SetBackend(noopChatBackend{}, BackendLocal, 16384, a.Model())
	if b, _ := a.budget(); b != 16384 {
		t.Fatalf("B = %d, want 16384", b)
	}
	if k := a.estimateFactor(); k != 1.0 {
		t.Fatalf("k = %v, want 1.0", k)
	}
}

func TestEstimateFactorRatchetsAndIsCapped(t *testing.T) {
	a := newBudgetAgent(65536, 0)
	gen := a.backendGeneration()
	if !a.learnFactor(gen, 1.3) || !a.learnFactor(gen, 1.4) {
		t.Fatal("ratio within the cap not learned")
	}
	if k := a.estimateFactor(); k != 1.4 {
		t.Fatalf("k = %v, want 1.4", k)
	}
	a.learnFactor(gen, 1.2)
	if k := a.estimateFactor(); k != 1.4 {
		t.Fatalf("k fell to %v", k)
	}
	if a.learnFactor(gen, 7) {
		t.Fatal("absurd ratio learned")
	}
	if k := a.estimateFactor(); k != 1.4 {
		t.Fatalf("k = %v after absurd ratio, want 1.4", k)
	}
}

// The parent and each new child share the registry's startup byte limit even
// as the history budget follows larger and smaller bindings.
func TestWindowSwitchKeepsToolResultCap(t *testing.T) {
	a := New(Config{Backend: noopChatBackend{}, MaxTokens: 4096, FollowModelWindow: true, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	payload := strings.Repeat("中文", 8192)
	check := func(subject *Agent, wantRaw int) {
		t.Helper()
		if got, _ := subject.budget(); got != wantRaw {
			t.Fatalf("raw budget=%d want %d", got, wantRaw)
		}
		subject.conv.Append(chat.Message{Role: chat.RoleTool, ToolCallID: "fixture", Content: payload})
		messages := subject.conv.Messages()
		kept := messages[len(messages)-1].Content
		limit := subject.tools.toolSearchCapBytes()
		if limit != 4096 || len(kept) > limit || len(kept) < limit-10 || !utf8.ValidString(kept) || !strings.Contains(kept, "truncated: tool output was") {
			t.Fatalf("result=%d bytes, registry=%d", len(kept), limit)
		}
	}
	for _, window := range []int{131072, 8192, 1024, 65536} {
		a.SetBackend(noopChatBackend{}, BackendLocal, window, a.Model())
		check(a, window)
		child := a.buildChildAgent(childSpec{MaxTurns: 1})
		check(child, window)
		child.sessionCancel()
	}
}

// A spawned child must capture the request budget associated with its own backend.
func TestWindowSwitchChildSnapshot(t *testing.T) {
	a := New(Config{Backend: noopChatBackend{}, MaxTokens: 32768, FollowModelWindow: true, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	large, small := &budgetIdentity{window: 131072}, &budgetIdentity{window: 8192}
	a.SetBackend(large, BackendLocal, large.window, "large")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			a.SetBackend(small, BackendLocal, small.window, "small")
			a.SetBackend(large, BackendLocal, large.window, "large")
		}
	}()
	for range 32 {
		child := a.buildChildAgent(childSpec{MaxTurns: 1})
		backend, _, bud, _ := child.backendState()
		raw, _ := child.limitsOf(bud)
		if raw != backend.(*budgetIdentity).window || (backend == large) != (child.Model() == "large") {
			t.Fatalf("child got %d for backend %+v", raw, backend)
		}
		child.sessionCancel()
	}
	<-done
}

type budgetIdentity struct {
	noopChatBackend
	window int
}

func TestWindowSwitchResizesParentAndChildHistory(t *testing.T) {
	a := New(Config{Backend: noopChatBackend{}, MaxTokens: 4096, ContextWindow: 131072, FollowModelWindow: true, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	payload := strings.Repeat("x", 4000)
	fill := func(subject *Agent) {
		t.Helper()
		for range 10 {
			subject.conv.Append(chat.Message{Role: chat.RoleTool, Content: payload})
		}
	}
	retained := func(subject *Agent) int {
		count := 0
		for _, m := range subject.conv.Messages() {
			if m.Role == chat.RoleTool && m.Content == payload {
				count++
			}
		}
		return count
	}
	fill(a)
	large := a.buildChildAgent(childSpec{MaxTurns: 1})
	defer large.sessionCancel()
	fill(large)
	if retained(a) != 10 || retained(large) != 10 {
		t.Fatalf("large history retained %d parent and %d child payloads", retained(a), retained(large))
	}
	a.SetBackend(noopChatBackend{}, BackendLocal, 9000, "small")
	a.conv.Append(chat.Message{Role: chat.RoleUser, Content: "next turn"})
	small := a.buildChildAgent(childSpec{MaxTurns: 1})
	defer small.sessionCancel()
	fill(small)
	if retained(a) >= 10 || retained(small) >= 10 || retained(large) != 10 {
		t.Fatalf("after switch retained %d parent %d new child %d detached child", retained(a), retained(small), retained(large))
	}
	a.conv.ReplaceRange(0, a.conv.Len(), nil)
	a.SetBackend(noopChatBackend{}, BackendLocal, 131072, "large")
	fill(a)
	if retained(a) != 10 {
		t.Fatalf("large rebound history retained %d payloads", retained(a))
	}

}
