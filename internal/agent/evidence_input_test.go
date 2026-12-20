package agent

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestEvidenceInput(t *testing.T) {
	for _, raw := range []string{"{}", "null", "[]", string([]byte{255}), `{"question":"hello"}`, `{"chunks":[]}`, `{"question":"hello","chunks":[null]}`, `{"question":"hello","chunks":[]}{}`, strings.Repeat(" ", 262145) + `{"question":"a","chunks":[]}`} {
		if _, err := EvidencePrompt(strings.NewReader(raw)); err == nil {
			t.Fatal("bad input accepted")
		}
	}
	for _, add := range []string{`"keep":null`, `"keep":9`, `"keep":0`, `"semantic":[0,0]`, `"semantic":[1]`, `"semantic":[null]`, `"semantic":null`, `"semantic":[-1]`, `"question":"x"`, `"Question":"x"`, `"more":[]`} {
		if _, err := EvidencePrompt(strings.NewReader(`{"question":"q","chunks":["a"],` + add + "}")); err == nil {
			t.Fatal(add)
		}
	}
	for _, chunks := range [][]string{{" "}, {strings.Repeat("b", 1251)}, {strings.Repeat("<", 1200), strings.Repeat(">", 1200)}} {
		buf, _ := json.Marshal(map[string]any{"chunks": chunks, "question": "a"})
		if _, err := EvidencePrompt(strings.NewReader(string(buf))); err == nil {
			t.Fatal("invalid chunk set accepted")
		}
	}
	for input, want := range map[string]string{
		`{"question":"hi","chunks":[]}`:                                          "hi",
		`{"question":"alpha","chunks":["alpha","beta"],"semantic":[1],"keep":1}`: `"index":0`,
		`{"question":"none","chunks":["alpha","beta"],"semantic":[1],"keep":1}`:  `"index":1`,
		`{"question":"none","chunks":["alpha","beta"],"keep":1}`:                 `"index":0`,
	} {
		s, err := EvidencePrompt(strings.NewReader(input))
		if err != nil || !strings.Contains(s, want) {
			t.Fatal(s, err)
		}
	}
}

func TestEvidenceInputLimits(t *testing.T) {
	for _, tc := range []struct {
		runes, chunks int
		accept        bool
	}{{900, 0, true}, {901, 0, false}, {1, 128, true}, {1, 129, false}} {
		raw, err := json.Marshal(map[string]any{"question": strings.Repeat("λ", tc.runes), "chunks": strings.Fields(strings.Repeat("a ", tc.chunks))})
		if err != nil {
			t.Fatal(err)
		}
		_, err = EvidencePrompt(strings.NewReader(string(raw)))
		if (err == nil) != tc.accept {
			t.Errorf("question runes=%d, chunks=%d: err=%v", tc.runes, tc.chunks, err)
		}
	}
}

func TestSelectedRemoteEvidence(t *testing.T) {
	prompt, err := EvidencePrompt(strings.NewReader(`{"question":"query","chunks":["omit-canary","retain-canary"],"semantic":[1],"keep":1}`))
	if err != nil {
		t.Fatal(err)
	}
	remote := &hookBackend{}
	a := New(Config{Backend: remote, BackendSecurityClass: BackendRemote, MaxTurns: 1, Output: io.Discard})
	if err := a.Run(t.Context(), prompt); err != nil {
		t.Fatal(err)
	}
	if !remote.sawText("retain-canary") || remote.sawText("omit-canary") {
		t.Fatal("unexpected remote excerpts")
	}
}
func TestEvidenceTieAndSourceOrder(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []int
	}{
		{`{"question":"ΟΣ","chunks":["other","ος"],"keep":1}`, []int{1}},
		{`{"question":"a b c","chunks":["a b b b c","a b c c c"],"keep":1}`, []int{0}},
		{`{"question":"a","chunks":["a","a a a x x","x x x"],"keep":1}`, []int{0}},
		{`{"question":"a","chunks":["a a a x x","a","x x x"],"keep":1}`, []int{0}},
		{`{"question":"alpha alpha beta","chunks":["beta","alpha"],"keep":1}`, []int{1}},
		{`{"question":"alpha","chunks":["alpha x","alpha y"],"keep":1}`, []int{0}},
		{`{"question":"unknown","chunks":["one","two","three"],"semantic":[2,0],"keep":2}`, []int{0, 2}},
	} {
		s, err := EvidencePrompt(strings.NewReader(tc.input))
		if err != nil {
			t.Fatal(err)
		}
		var passages []struct{ Index int }
		if err := json.Unmarshal([]byte(strings.Split(s, "\n")[1]), &passages); err != nil || len(passages) != len(tc.want) {
			t.Fatal(s, err)
		}
		for i, p := range passages {
			if tc.want[i] != p.Index {
				t.Fatal(s)
			}
		}
	}
}

func TestSurrogateReplacement(t *testing.T) {
	prompt, err := EvidencePrompt(strings.NewReader(`{"question":"\ud800","chunks":[]}`))
	if err != nil || prompt != "�" {
		t.Fatal(prompt, err)
	}
}

func TestEvidenceEquivalentBM25(t *testing.T) {
	c := []string{"a a b b c c c c c c c c c c", "a a a b b b c c c d d d d d", strings.Repeat("x ", 14), strings.Repeat("y ", 14)}
	for i := 0; i < 2; i++ {
		e := evidenceInput{question: "a b c", chunks: c, keep: 1}
		got := e.selectIndices()
		if got[0] != 0 {
			t.Errorf("equal score for %q and %q but selected %v", c[0], c[1], got)
		}
		c[0], c[1] = c[1], c[0]
	}
}

func TestEvidenceBM25EqualSums(t *testing.T) {
	left := strings.Repeat("a ", 3) + strings.Repeat("b ", 24)
	right := strings.Repeat("a ", 6) + strings.Repeat("b ", 6) + strings.Repeat("x ", 15)
	for _, chunks := range [][]string{{left, right}, {right, left}} {
		data, _ := json.Marshal(map[string]any{"question": "a b", "chunks": chunks, "keep": 1})
		got, err := EvidencePrompt(strings.NewReader(string(data)))
		if err != nil || !strings.Contains(got, "\"index\":0") {
			t.Errorf("expected tie to retain index 0, got %q err %v", got, err)
		}
	}
}

func TestEvidenceRetrievalStats(t *testing.T) {
	b, err := os.ReadFile("../../cmd/axis/testdata/evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	var ss []struct {
		Chunks []string
		Cases  []struct {
			Question       string
			Want, Semantic []int
		}
	}
	if err = json.Unmarshal(b, &ss); err != nil {
		t.Fatal(err)
	}
	var hits [3]int
	for _, s := range ss {
		for _, c := range s.Cases {
			q := evidenceInput{question: c.Question, chunks: s.Chunks, keep: 3}
			lex := q.selectIndices()
			q.semantic = c.Semantic
			for i, rank := range [][]int{lex, c.Semantic, q.selectIndices()} {
				hit := true
				for _, want := range c.Want {
					if !slices.Contains(rank, want) {
						hit = false
					}
				}
				if hit {
					hits[i]++
				}
			}
		}
	}
	t.Logf("lex/semantic/merged hits: %v", hits)
	if hits != [3]int{16, 23, 24} {
		t.Fatal(hits)
	}
}

func TestEvidenceRepeatedTies(t *testing.T) {
	chunks := []string{strings.Repeat("a b ", 6) + strings.Repeat("x ", 15), strings.Repeat("a ", 3) + strings.Repeat("b ", 24)}
	for range 2 {
		for _, n := range []int{1, 197, 225} {
			e := evidenceInput{question: strings.Repeat("a b ", n), chunks: chunks, keep: 1}
			if got := e.selectIndices(); got[0] != 0 {
				t.Errorf("query repeated %d times: expected first passage, got %d", n, got[0])
			}
		}
		chunks[0], chunks[1] = chunks[1], chunks[0]
	}
}

func TestEvidenceRoundingBoundary(t *testing.T) {
	makechunk := func(a, b, x int) string {
		return strings.Repeat("a ", a) + strings.Repeat("b ", b) + strings.Repeat("x ", x)
	}
	chunks := []string{makechunk(14, 47, 49), makechunk(23, 23, 64)}
	for range 10 {
		chunks = append(chunks, "a b")
	}
	for range 12 {
		chunks = append(chunks, makechunk(0, 0, 18))
	}
	for range 24 {
		chunks = append(chunks, makechunk(0, 0, 17))
	}
	for range 2 {
		input, _ := json.Marshal(map[string]any{"question": "a b", "chunks": chunks, "keep": 1})
		got, err := EvidencePrompt(strings.NewReader(string(input)))
		if err != nil || !strings.Contains(got, "\"index\":0") {
			t.Errorf("first doc has %d a's, expected index 0, got %s err=%v", strings.Count(chunks[0], "a"), got, err)
		}
		chunks[0], chunks[1] = chunks[1], chunks[0]
	}
}
