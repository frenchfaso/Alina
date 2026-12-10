//go:build alina_pilot

package alina

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Opt-in paired pilot. The only live service is Alina's configured inference
// provider. The catalog fixture, scheduler, family and delivery tests are local.
func TestFreehandPilot(t *testing.T) {
	var c struct {
		ID, Kind, Input, Follow string
		Files                   map[string]string
	}
	file := os.Getenv("ALINA_PILOT_CASE")
	if file == "" {
		t.Skip("set ALINA_PILOT_CASE to a prepared case")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	if c.Kind == "regression" {
		TestJobRetryRecoversBothUsersInTheirOriginalChats(t)
		fmt.Println("PILOT", jsonText(map[string]any{"id": c.ID, "mode": "simulated", "pass": true}))
		return
	}
	cfg := DefaultConfig()
	cfg.Model = "gpt-6.2-sol"
	cfg.ReasoningEffort = "medium"
	cfg.ModelTimeout = 90
	client := newHTTPClient()
	// No refresh or mutation of the login used by the running service.
	auth := &Auth{Dir: os.Getenv("ALINA_PILOT_AUTH"), Client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("pilot needs a valid existing login")
	})}}
	provider := &Provider{Config: cfg, Client: client, Auth: auth}
	started := time.Now()
	var mu sync.Mutex
	var calls, checks, folds, recalls, workers int
	peakInput := 0
	var usage TokenUsage
	var root string
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	model := modelFunc(func(requestCtx context.Context, s string, m []Message, specs []ToolSpec, delta func(string)) (Message, error) {
		allowed := map[string]bool{"read": true, "evidence": true}
		if c.Kind == "reminder" {
			allowed["schedule"] = true
		}
		if c.Kind == "delegate" {
			allowed["delegate"] = true
		}
		// Preserve the model-facing descriptions under study while keeping every
		// executable action inside the fixture. Disabled tools are never advertised.
		visible := make([]ToolSpec, 0, len(specs))
		for _, spec := range specs {
			if allowed[spec.Name] {
				visible = append(visible, spec)
			}
		}
		msg, err := provider.Complete(requestCtx, s, m, visible, delta)
		mu.Lock()
		defer mu.Unlock()
		calls++
		if msg.Usage != nil {
			usage.add(*msg.Usage)
			peakInput = max(peakInput, msg.Usage.InputTokens)
		}
		if strings.HasPrefix(s, "checkpoint-") {
			checks++
		}
		for _, tc := range msg.Calls {
			if !hasTool(visible, tc.Name) {
				return Message{}, errors.New("tool outside pilot")
			}
			var a struct {
				Path, Action string
				Files        []string
				Summary      *string
			}
			if json.Unmarshal([]byte(tc.Arguments), &a) != nil {
				return Message{}, errors.New("invalid call")
			}
			if tc.Name == "evidence" {
				if a.Summary != nil {
					folds++
				} else {
					recalls++
				}
			}
			if tc.Name == "delegate" && a.Action == "start" {
				workers++
			}
			paths := a.Files
			if tc.Name == "read" {
				paths = append(paths, a.Path)
			}
			for _, p := range paths {
				if !filepath.IsAbs(p) {
					p = filepath.Join(root, p)
				}
				if !within(root, filepath.Clean(p)) {
					return Message{}, errors.New("file outside pilot")
				}
			}
		}
		return msg, err
	})
	e := delegateTestEngine(t, model)
	eventLog, err := openEventLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer eventLog.Close()
	e.Events = eventLog

	e.Config.WorkDir = e.Workspace()
	root = e.Workspace()
	e.Config.ContextTokens = 24000
	e.Config.MaxSteps = 12
	j := &runningJob{Job: Job{ID: "pilot-" + randomID(), Session: "pilot-" + randomID(), Owner: "local", Kind: "chat", Input: c.Input}, ctx: ctx, steerSignal: make(chan struct{}, 1)}
	work := root
	if c.Kind == "worker" {
		j.Kind = "delegate"
		j.Model = cfg.Model
		j.Reasoning = "medium"
		j.model = &catalogModel{ID: cfg.Model, Levels: []string{"medium"}, Default: "medium", Context: 24000}
		work = e.delegateWorkspace(j)
	}
	for name, body := range c.Files {
		if filepath.Base(name) != name {
			t.Fatal("invalid fixture")
		}
		if err = writeText(filepath.Join(work, name), body); err != nil {
			t.Fatal(err)
		}
	}
	ans, runErr := e.turn(j)
	out := []string{ans}
	if runErr == nil && c.Follow != "" {
		j2 := &runningJob{Job: Job{ID: "pilot-" + randomID(), Session: j.Session, Owner: j.Owner, Kind: "chat", Input: c.Follow}, ctx: ctx, steerSignal: make(chan struct{}, 1)}
		var a string
		a, runErr = e.turn(j2)
		out = append(out, a)
	}
	row := map[string]any{"id": c.ID, "mode": "live", "answers": out, "calls": calls, "elapsed_ms": time.Since(started).Milliseconds(), "usage": usage, "fold_requests": folds, "recall_requests": recalls, "checkpoints": checks, "workers": workers}
	if log, err := os.ReadFile(eventLog.path); err == nil {
		row["successful_folds"] = strings.Count(string(log), `"msg":"worker.evidence_folded"`)
		row["successful_recalls"] = strings.Count(string(log), `"msg":"worker.evidence_read"`)
	}
	row["peak_input_tokens"] = peakInput
	if c.Kind == "reminder" {
		row["tasks"] = e.Scheduler.List()
	}
	if c.Kind == "delegate" {
		for _, child := range j.delegates {
			row["worker_report_bytes"] = len(child.Output)
		}
	}
	if runErr != nil {
		row["error"] = runErr.Error()
	}
	fmt.Println("PILOT", jsonText(row))
}
