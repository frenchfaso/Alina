package alina

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerCanFoldAndPageEvidence(t *testing.T) {
	line := strings.Repeat("ö", 47)
	input := strings.Repeat(line+"\n", 200)
	var ref, original string
	steps := 0
	e := newTestEngine(t, modelFunc(func(_ context.Context, _ string, ms []Message, tools []ToolSpec, _ func(string)) (Message, error) {
		steps++
		if !hasTool(tools, "evidence") || !strings.Contains(ms[len(ms)-1].Content, "Context ~") {
			t.Fatal("missing worker context controls")
		}
		call := func(name, args string) (Message, error) {
			return Message{Role: "assistant", Calls: []ToolCall{{ID: fmt.Sprint(steps), Name: name, Arguments: args}}}, nil
		}
		switch steps {
		case 1:
			return call("read", `{"path":"sample.txt"}`)
		case 2:
			out := ms[len(ms)-2].Content
			header, body, ok := strings.Cut(out, "\n")
			if !ok {
				t.Fatal("missing evidence header")
			}
			ref = strings.TrimSuffix(strings.TrimPrefix(header, "[evidence "), "]")
			original = body
			if !strings.Contains(body, line) {
				t.Fatal("result missing")
			}
			return call("evidence", jsonText(map[string]any{"ref": ref, "summary": "Reference verified in sample.txt."}))
		case 3:
			for _, m := range ms {
				if strings.Contains(m.Content, line) {
					t.Fatal("folded payload still in working context")
				}
			}
			if !strings.HasPrefix(ms[len(ms)-2].Content, "Folded ") {
				t.Fatal(ms[len(ms)-2])
			}
			return call("evidence", jsonText(map[string]any{"ref": ref}))
		case 4:
			var page struct {
				Text     string
				Next     int `json:"next_offset"`
				Complete bool
			}
			if err := json.Unmarshal([]byte(ms[len(ms)-2].Content), &page); err != nil || page.Complete || page.Text != original[:page.Next] {
				t.Fatal("invalid evidence page", err)
			}
			return Message{Role: "assistant", Content: "Original verified."}, nil
		}
		return Message{}, fmt.Errorf("unexpected step")
	}))
	j := &runningJob{Job: Job{ID: "first", Session: "first", Kind: "delegate", Model: delegateModel, Input: "Check the file."}, ctx: e.ctx, model: &catalogModel{ID: delegateModel, Context: 32000}}
	if err := writeText(filepath.Join(e.delegateWorkspace(j), "sample.txt"), input); err != nil {
		t.Fatal(err)
	}
	if _, err := e.turn(j); err != nil || steps != 4 {
		t.Fatal(steps, err)
	}
	data, err := os.ReadFile(e.workerEvidencePath(j, ref))
	if err != nil || string(data) != original {
		t.Fatal("stored source changed")
	}
	other := &runningJob{Job: Job{Kind: "delegate", ID: "other"}}
	if _, err = e.workerEvidence(other, nil, jsonText(map[string]string{"ref": ref})); err == nil {
		t.Fatal("different worker read this worker's evidence")
	}
	for _, kind := range []string{"chat", "initiative", "dream"} {
		if hasTool(e.toolsFor(&runningJob{Job: Job{Kind: kind}}), "evidence") {
			t.Fatal(kind)
		}
	}
}
