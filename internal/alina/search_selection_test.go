package alina

import (
	"context"
	"strings"
	"testing"
)

func TestSearchSelectionDefaultsAndOverrides(t *testing.T) {
	e, count, _, bodies, mu := controlEngine(t)
	p := e.Model.(*Provider)
	e.Search = &Search{Config: e.Config.Search, Provider: p, Client: p.Client}
	ctx := context.WithValue(e.ctx, reasoningEffortKey{}, "low")
	for _, kind := range []string{"chat", "delegate"} {
		j := &runningJob{Job: Job{ID: "search-" + kind, Session: kind, Kind: kind, Model: defaultModel, Reasoning: "low"}, ctx: ctx}
		if _, err := e.tool(j, ToolCall{Name: "web_search", Arguments: `{"query":"fixture"}`}); err != nil {
			t.Fatal(err)
		}
	}
	j := &runningJob{Job: Job{ID: "search-override", Kind: "chat"}, ctx: e.ctx}
	for _, raw := range []string{
		`{"query":"fixture","model":"small-fixture","reasoning":"none"}`,
		`{"query":"fixture","model":"small-fixture"}`,
		`{"query":"fixture","reasoning":"high"}`,
	} {
		if _, err := e.tool(j, ToolCall{Name: "web_search", Arguments: raw}); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{`{"query":"fixture","model":"hidden-fixture"}`, `{"query":"fixture","model":"small-fixture","reasoning":"medium"}`, `{"query":"fixture","provider":"brave","model":"gpt-6-astra"}`} {
		if _, err := e.tool(j, ToolCall{Name: "web_search", Arguments: raw}); err == nil {
			t.Fatalf("accepted invalid override %s", raw)
		}
	}
	j.Kind = "delegate"
	if _, err := e.tool(j, ToolCall{Name: "web_search", Arguments: `{"query":"fixture","model":"gpt-6-astra"}`}); err == nil {
		t.Fatal("delegate changed model")
	}
	if strings.Contains(jsonText(searchSpec(false)), `"model"`) {
		t.Fatal("delegate schema exposes overrides")
	}
	if count.Load() != 1 {
		t.Fatal("catalog fetched repeatedly", count.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	want := []searchSelection{
		{"gpt-6.3-astra", "medium"}, // chat
		{"gpt-6.3-astra", "medium"}, // worker
		{"small-fixture", "none"},
		{"small-fixture", "high"}, // catalog default when medium is unavailable
		{"gpt-6.3-astra", "high"},
	}
	if len(*bodies) != len(want) {
		t.Fatal(len(*bodies))
	}
	for n, b := range *bodies {
		if b["model"] != want[n].Model || b["reasoning"].(map[string]any)["effort"] != want[n].Effort {
			t.Fatal("selection mismatch", n, want[n], b)
		}
		if strings.Contains(jsonText(b["input"]), "soul") {
			t.Fatal("chat context leaked")
		}
	}
	if e.Config.Model != defaultModel || e.Search.openAIModel() != defaultSearchModel {
		t.Fatal("override changed defaults")
	}
}
