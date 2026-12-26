package alina

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type Message struct {
	ArchiveID   string            `json:"archive_id,omitempty"`
	Role        string            `json:"role"`
	Content     string            `json:"content"`
	Calls       []ToolCall        `json:"calls,omitempty"`
	CallID      string            `json:"call_id,omitempty"`
	Raw         []json.RawMessage `json:"raw,omitempty"`
	Reasoning   string            `json:"reasoning,omitempty"`
	Runtime     bool              `json:"runtime,omitempty"`
	Checkpoint  bool              `json:"checkpoint,omitempty"`
	Usage       *TokenUsage       `json:"usage,omitempty"`
	Context     *contextSample    `json:"context_sample,omitempty"`
	Attachments []Attachment      `json:"attachments,omitempty"`
	imageInputs []string
}
type ToolSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}
type Model interface {
	Complete(context.Context, string, []Message, []ToolSpec, func(string)) (Message, error)
}
type Provider struct {
	Config         Config
	Auth           *Auth
	Client         *http.Client
	BaseURL        string
	VisionDisabled bool
	Workspace      string
}

// Keep routing identifiers local while retaining a stable per-session cache key.
func providerSession(session string) string {
	if strings.Contains(session, "tg-") {
		return "tg-" + contentID(session)[:32]
	}
	return session
}

func (p *Provider) Complete(ctx context.Context, session string, msg []Message, tools []ToolSpec, delta func(string)) (Message, error) {
	if selected, ok := ctx.Value(selectedModelKey{}).(catalogModel); ok {
		copy := *p
		copy.Config.Model = selected.ID
		copy.VisionDisabled = !selected.Vision
		p = &copy
		effort := p.reasoningEffort(ctx)
		if !slices.Contains(selected.Levels, effort) {
			effort = selected.Default
		}
		ctx = context.WithValue(ctx, reasoningEffortKey{}, effort)
	}
	if p.Config.Provider == "chatgpt" {
		return p.chatGPTResponses(ctx, p.Config.Model, session, msg, tools, false, delta)
	}
	if p.Config.OpenCodeKey == "" {
		return Message{}, errors.New("OpenCode Go key missing: alina setup")
	}
	switch p.Config.OpenCodeAPI {
	case "responses":
		return p.responses(ctx, p.endpoint("https://opencode.ai/zen/go/v1/responses"), p.Config.Model, p.Config.OpenCodeKey, "", session, msg, tools, false, delta)
	case "messages":
		return p.anthropic(ctx, session, msg, tools)
	default:
		return p.chat(ctx, session, msg, tools)
	}
}
func (p *Provider) endpoint(fallback string) string {
	if p.BaseURL != "" {
		return p.BaseURL
	}
	return fallback
}
func (p *Provider) headers(key, session string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "x-opencode-session": providerSession(session)}
}
func (p *Provider) chat(ctx context.Context, session string, msg []Message, tools []ToolSpec) (Message, error) {
	messages := []any{}
	for _, m := range msg {
		j := map[string]any{"role": m.Role, "content": nonVisualText(m)}
		if m.CallID != "" {
			j["tool_call_id"] = m.CallID
		}
		if m.Reasoning != "" {
			j["reasoning_content"] = m.Reasoning
		}
		if len(m.Calls) > 0 {
			calls := []any{}
			for _, c := range m.Calls {
				calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": c.Arguments}})
			}
			j["tool_calls"] = calls
		}
		messages = append(messages, j)
	}
	ts := []any{}
	for _, t := range tools {
		ts = append(ts, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Parameters}})
	}
	body := map[string]any{"model": p.Config.Model, "messages": messages, "stream": false}
	if len(ts) > 0 {
		body["tools"] = ts
	}
	var r struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
				Calls     []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	e := requestJSON(ctx, p.modelClient(), "POST", p.endpoint("https://opencode.ai/zen/go/v1/chat/completions"), body, p.headers(p.Config.OpenCodeKey, session), &r)
	if e != nil {
		return Message{}, e
	}
	if len(r.Choices) == 0 {
		return Message{}, errors.New("provider returned no choices")
	}
	if reason := r.Choices[0].FinishReason; reason == "length" || reason == "content_filter" {
		return Message{}, errors.New("provider response truncated or filtered; no tools executed")
	}
	m := r.Choices[0].Message
	out := Message{Role: "assistant", Content: m.Content, Reasoning: m.Reasoning}
	for _, c := range m.Calls {
		out.Calls = append(out.Calls, ToolCall{c.ID, c.Function.Name, c.Function.Arguments})
	}
	return out, validateAssistant(out)
}
func (p *Provider) anthropic(ctx context.Context, session string, msg []Message, tools []ToolSpec) (Message, error) {
	var system string
	messages := []any{}
	for _, m := range msg {
		if m.Role == "system" {
			system = m.Content
			continue
		}
		role := m.Role
		blocks := []any{}
		if role == "tool" {
			role = "user"
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": m.CallID, "content": nonVisualText(m)})
		} else {
			if m.Role == "assistant" && rawProtocol(m.Raw) == "messages" {
				for _, raw := range m.Raw {
					var b any
					if json.Unmarshal(raw, &b) == nil {
						blocks = append(blocks, b)
					}
				}
			} else {
				if m.Content != "" || len(m.Attachments) > 0 {
					blocks = append(blocks, map[string]any{"type": "text", "text": nonVisualText(m)})
				}
				for _, c := range m.Calls {
					var input any
					if json.Unmarshal([]byte(c.Arguments), &input) != nil {
						return Message{}, errors.New("invalid tool arguments")
					}
					blocks = append(blocks, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": input})
				}
			}
		}
		messages = append(messages, map[string]any{"role": role, "content": blocks})
	}
	ts := []any{}
	for _, t := range tools {
		ts = append(ts, map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.Parameters})
	}
	body := map[string]any{"model": p.Config.Model, "system": system, "messages": messages, "max_tokens": 4096}
	if len(ts) > 0 {
		body["tools"] = ts
	}
	var r struct {
		Content    []json.RawMessage `json:"content"`
		StopReason string            `json:"stop_reason"`
	}
	h := p.headers(p.Config.OpenCodeKey, session)
	h["x-api-key"] = p.Config.OpenCodeKey
	h["anthropic-version"] = "2023-06-01"
	if e := requestJSON(ctx, p.modelClient(), "POST", p.endpoint("https://opencode.ai/zen/go/v1/messages"), body, h, &r); e != nil {
		return Message{}, e
	}
	if r.StopReason == "max_tokens" {
		return Message{}, errors.New("provider response truncated; no tools executed")
	}
	out := Message{Role: "assistant", Raw: r.Content}
	for _, b := range r.Content {
		var j struct {
			Type, Text, ID, Name string
			Input                json.RawMessage
		}
		if e := json.Unmarshal(b, &j); e != nil {
			return Message{}, e
		}
		if j.Type == "text" {
			out.Content += j.Text
		}
		if j.Type == "tool_use" {
			out.Calls = append(out.Calls, ToolCall{j.ID, j.Name, string(j.Input)})
		}
	}
	return out, validateAssistant(out)
}

func responseInput(msg []Message) (string, []any) {
	var system string
	input := []any{}
	for _, m := range msg {
		text := messageText(m)
		var content any = text
		if len(m.imageInputs) > 0 {
			blocks := []any{map[string]any{"type": "input_text", "text": text}}
			for _, data := range m.imageInputs {
				blocks = append(blocks, map[string]any{"type": "input_image", "image_url": data, "detail": "high"})
			}
			content = blocks
		}
		if m.Role == "system" {
			system = m.Content
			continue
		}
		if m.Role == "tool" {
			input = append(input, map[string]any{"type": "function_call_output", "call_id": m.CallID, "output": content})
			continue
		}
		if m.Role == "assistant" && rawProtocol(m.Raw) == "responses" {
			for _, raw := range m.Raw {
				input = append(input, raw)
			}
			continue
		}
		if text != "" || len(m.imageInputs) > 0 {
			input = append(input, map[string]any{"role": m.Role, "content": content})
		}
		for _, c := range m.Calls {
			input = append(input, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": c.Arguments})
		}
	}
	return system, input
}

// A provider change keeps the shared transcript, but raw wire items belong to
// their original protocol. Other adapters rebuild from parsed text/tool calls.
func rawProtocol(items []json.RawMessage) string {
	for _, item := range items {
		var tag struct{ Type string }
		if json.Unmarshal(item, &tag) != nil {
			return ""
		}
		switch tag.Type {
		case "message", "function_call", "reasoning", "web_search_call":
			return "responses"
		case "text", "tool_use", "thinking", "redacted_thinking":
			return "messages"
		}
	}
	return ""
}

type responseBody struct {
	Output []json.RawMessage `json:"output"`
	Status string            `json:"status"`
	Usage  *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		InputDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
	Error             *providerErrorDetail `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

// Known Responses capabilities are independent of the installation default.
// Cached catalog metadata supplies reasoning capabilities for other models.
func gpt6ResponsesModel(model string) bool {
	return usesDeveloperPrefix(model) || model == "gpt-6.1-sol" || model == "gpt-6-sol" || model == "gpt-6-astra"
}

func usesDeveloperPrefix(model string) bool {
	return model == "gpt-6.3-astra" || model == "gpt-6.2-sol" || model == "gpt-6.2-astra"
}

func (p *Provider) responsesReasoning(ctx context.Context, model string, search bool) string {
	if gpt6ResponsesModel(model) || ctx.Value(selectedModelKey{}) != nil || search {
		return p.reasoningEffort(ctx)
	}
	return ""
}

type commentaryKey struct{}

func (p *Provider) responses(ctx context.Context, endpoint, model, key, account, session string, msg []Message, tools []ToolSpec, search bool, delta func(string)) (Message, error) {
	started := time.Now()
	session = providerSession(session)
	system, input := responseInput(p.prepareImages(msg))
	// Keep the reusable developer prompt in the cacheable conversation prefix.
	if system != "" && usesDeveloperPrefix(model) {
		input = append([]any{map[string]any{"role": "developer", "content": system}}, input...)
		system = ""
	}
	ts := []any{}
	for _, t := range tools {
		ts = append(ts, map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Parameters, "strict": false})
	}
	if search {
		ts = append(ts, map[string]any{"type": "web_search"})
	}
	body := map[string]any{"model": model, "instructions": system, "input": input, "store": false, "stream": true, "tools": ts}
	if effort := p.responsesReasoning(ctx, model, search); effort != "" {
		body["reasoning"] = map[string]any{"effort": effort}
	}
	if gpt6ResponsesModel(model) {
		verbosity := p.Config.Verbosity
		if verbosity == "" {
			verbosity = "low"
		}
		body["text"] = map[string]any{"verbosity": verbosity}
		body["prompt_cache_key"] = "alina-" + session
	}
	if account != "" {
		body["include"] = []string{"reasoning.encrypted_content"}
		body["parallel_tool_calls"] = false
	}
	if search {
		body["tool_choice"] = "required"
	}
	b, e := json.Marshal(body)
	if e != nil {
		return Message{}, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if e != nil {
		return Message{}, e
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "alina/"+Version)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("x-opencode-session", session)
	if account != "" {
		req.Header.Set("ChatGPT-Account-ID", account)
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		req.Header.Set("originator", "alina")
		req.Header.Set("session-id", session)
	}
	client := p.modelClient()
	r, e := client.Do(req)
	if e != nil {
		if ctx.Err() != nil {
			return Message{}, ctx.Err()
		}
		return Message{}, newNetworkFailure(ctx, client, e)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return Message{}, fmt.Errorf("model request failed (check account, model and endpoint): %w", &remoteHTTPError{Status: r.StatusCode})
	}
	requestID := providerMetadata(r.Header.Get("x-request-id"))
	var result responseBody
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if e = decodeLimited(r.Body, &result); e != nil {
			return Message{}, e
		}
	} else {
		done := false
		items := map[int]json.RawMessage{}
		progress, _ := ctx.Value(commentaryKey{}).(func(string))
		trace, _ := ctx.Value(networkTraceKey{}).(*networkTrace)
		e = readSSE(r.Body, func(data []byte) error {
			if string(data) == "[DONE]" {
				return nil
			}
			var ev struct {
				Type        string               `json:"type"`
				Delta       string               `json:"delta"`
				Response    responseBody         `json:"response"`
				OutputIndex int                  `json:"output_index"`
				Item        json.RawMessage      `json:"item"`
				Error       *providerErrorDetail `json:"error"`
				Code        string               `json:"code"`
				Param       string               `json:"param"`
			}
			if e := json.Unmarshal(data, &ev); e != nil {
				return e
			}
			switch ev.Type {
			case "response.output_item.done":
				if ev.OutputIndex < 0 || len(ev.Item) == 0 || string(ev.Item) == "null" {
					return errors.New("invalid completed output item")
				}
				items[ev.OutputIndex] = ev.Item
				// Publish only complete, explicitly public commentary. Partial text,
				// reasoning and final answers must never become progress drafts.
				if progress != nil {
					var item struct{ Type, Role, Phase string }
					if json.Unmarshal(ev.Item, &item) == nil && item.Type == "message" && item.Role == "assistant" && item.Phase == "commentary" {
						if msg, err := parseResponse([]json.RawMessage{ev.Item}); err == nil {
							progress(msg.Content)
						}
					}
				}
			case "response.output_text.delta":
				if trace != nil && trace.firstText == 0 && ev.Delta != "" {
					trace.firstText = time.Since(trace.started)
				}
				if delta != nil {
					delta(ev.Delta)
				}
			case "response.completed", "response.done":
				result = ev.Response
				done = true
				return io.EOF // Terminal event, even if the peer keeps the connection open.
			case "response.failed", "response.incomplete", "error":
				detail := ev.Error
				if detail == nil {
					detail = &providerErrorDetail{Code: ev.Code, Param: ev.Param}
				} else {
					if detail.Code == "" {
						detail.Code = ev.Code
					}
					if detail.Param == "" {
						detail.Param = ev.Param
					}
				}
				result = ev.Response
				return responseFailure(ev.Type, result, detail, requestID)
			}
			return nil
		})
		if e != nil && !(done && errors.Is(e, io.EOF)) {
			return Message{Usage: responseUsage(result, started)}, e
		}
		if !done {
			return Message{}, &providerResponseError{Event: "stream.interrupted", RequestID: requestID}
		}
		// The ChatGPT backend may omit output from the terminal envelope.
		// Keep complete items (including tool calls and encrypted reasoning),
		// but never turn a disconnected or failed stream into a successful turn.
		if len(result.Output) == 0 {
			indices := make([]int, 0, len(items))
			for index := range items {
				indices = append(indices, index)
			}
			sort.Ints(indices)
			for _, index := range indices {
				result.Output = append(result.Output, items[index])
			}
		}
	}
	if result.Error != nil || result.Status == "failed" || result.Status == "incomplete" {
		return Message{Usage: responseUsage(result, started)}, responseFailure("response.failed", result, nil, requestID)
	}
	out, err := parseResponse(result.Output)
	out.Usage = responseUsage(result, started)
	return out, err
}
func parseResponse(raw []json.RawMessage) (Message, error) {
	out := Message{Role: "assistant", Raw: raw}
	seen := map[string]bool{}
	sources := []string{}
	for _, b := range raw {
		var j struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type        string                              `json:"type"`
				Text        string                              `json:"text"`
				Refusal     string                              `json:"refusal"`
				Annotations []struct{ Type, URL, Title string } `json:"annotations"`
			} `json:"content"`
		}
		if e := json.Unmarshal(b, &j); e != nil {
			return out, e
		}
		if j.Type == "function_call" {
			out.Calls = append(out.Calls, ToolCall{j.CallID, j.Name, j.Arguments})
		}
		for _, c := range j.Content {
			if c.Type == "output_text" {
				out.Content += c.Text
			}
			if c.Type == "refusal" {
				out.Content += c.Refusal
			}
			for _, a := range c.Annotations {
				if a.Type == "url_citation" && !seen[a.URL] {
					u := a.URL
					if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
						seen[u] = true
						sources = append(sources, fmt.Sprintf("%s — %s", a.Title, u))
					}
				}
			}
		}
	}
	if len(sources) > 0 {
		out.Content += "\n\nSources:\n" + strings.Join(sources, "\n")
	}
	return out, validateAssistant(out)
}

var errEmptyResponse = errors.New("provider returned no answer or tool calls")
var errInvalidCalls = errors.New("provider returned invalid or duplicate tool calls; no tools executed")

func validateAssistant(m Message) error {
	if strings.TrimSpace(m.Content) == "" && len(m.Calls) == 0 {
		return errEmptyResponse
	}
	seen := map[string]bool{}
	for _, c := range m.Calls {
		var args map[string]json.RawMessage
		if c.ID == "" || c.Name == "" || seen[c.ID] || json.Unmarshal([]byte(c.Arguments), &args) != nil || args == nil {
			return errInvalidCalls
		}
		seen[c.ID] = true
	}
	return nil
}
func readSSE(r io.Reader, fn func([]byte) error) error {
	s := bufio.NewScanner(io.LimitReader(r, 32<<20))
	s.Buffer(make([]byte, 4096), 8<<20)
	var lines []string
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		e := fn([]byte(strings.Join(lines, "\n")))
		lines = nil
		return e
	}
	for s.Scan() {
		line := s.Text()
		if line == "" {
			if e := flush(); e != nil {
				return e
			}
		} else if strings.HasPrefix(line, "data:") {
			lines = append(lines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if e := s.Err(); e != nil {
		if errors.Is(e, bufio.ErrTooLong) {
			return e
		}
		return &networkFailure{cause: e}
	}
	return flush()
}

func (p *Provider) chatGPTResponses(ctx context.Context, model, session string, msg []Message, tools []ToolSpec, search bool, delta func(string)) (Message, error) {
	return authenticatedRequest(ctx, p.Auth, func(c Credential) (Message, error) {
		return p.responses(ctx, p.endpoint("https://chatgpt.com/backend-api/codex/responses"), model, c.Access, c.AccountID, session, msg, tools, search, delta)
	})
}
