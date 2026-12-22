package proxy

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

type sseEvent struct {
	Event string
	Data  map[string]any
	Raw   string
}

func parseSSE(t *testing.T, raw string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, block := range strings.Split(raw, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var ev sseEvent
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.HasPrefix(line, "event:") {
				ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				ev.Raw = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				_ = json.Unmarshal([]byte(ev.Raw), &ev.Data)
			}
		}
		if ev.Event != "" || ev.Raw != "" {
			out = append(out, ev)
		}
	}
	return out
}

func sseUpstream(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("data: ")
		b.WriteString(l)
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestResponsesStreamTextAndToolCall(t *testing.T) {
	upstream := sseUpstream(
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"mcp__fs__read","arguments":"{\"path\":"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		`[DONE]`,
	)
	rec := httptest.NewRecorder()
	uni := &UnifiedReq{Origin: ProtoResponses, ToolAlias: map[string]ToolAlias{
		"mcp__fs__read": {Namespace: "mcp__fs", Name: "read"},
	}}
	p, c, err := relayTranslatedStream(rec, ProtoResponses, strings.NewReader(upstream), uni, "deepseek-v4.1-flash-1214")
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	if p != 10 || c != 5 {
		t.Fatalf("usage = %d/%d, want 10/5", p, c)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	evs := parseSSE(t, rec.Body.String())
	if len(evs) == 0 || evs[0].Event != "response.created" {
		t.Fatalf("first event = %+v", evs)
	}
	var textDeltas []string
	var argDeltas []string
	var addedTool map[string]any
	var doneTool map[string]any
	var completed map[string]any
	for _, ev := range evs {
		switch ev.Event {
		case "response.output_text.delta":
			textDeltas = append(textDeltas, ev.Data["delta"].(string))
		case "response.function_call_arguments.delta":
			argDeltas = append(argDeltas, ev.Data["delta"].(string))
		case "response.output_item.added":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "function_call" {
				addedTool = item
			}
		case "response.output_item.done":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "function_call" {
				doneTool = item
			}
		case "response.completed":
			completed = ev.Data["response"].(map[string]any)
		}
	}
	if strings.Join(textDeltas, "") != "Hello world" {
		t.Fatalf("text deltas = %v", textDeltas)
	}
	if addedTool == nil || addedTool["name"] != "read" || addedTool["namespace"] != "mcp__fs" || addedTool["call_id"] != "call_1" {
		t.Fatalf("added tool item = %+v", addedTool)
	}
	if strings.Join(argDeltas, "") != `{"path":"a.txt"}` {
		t.Fatalf("arg deltas = %v", argDeltas)
	}
	if doneTool == nil || doneTool["arguments"] != `{"path":"a.txt"}` || doneTool["status"] != "completed" {
		t.Fatalf("done tool = %+v", doneTool)
	}
	if completed == nil {
		t.Fatal("no response.completed")
	}
	usage := completed["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 10 || usage["output_tokens"].(float64) != 5 || usage["total_tokens"].(float64) != 15 {
		t.Fatalf("completed usage = %+v", usage)
	}
	output := completed["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output items = %d, want 2: %+v", len(output), output)
	}
	msg := output[0].(map[string]any)
	if msg["type"] != "message" {
		t.Fatalf("first output not message: %+v", msg)
	}
}

func TestAnthropicStreamTextAndToolCall(t *testing.T) {
	upstream := sseUpstream(
		`{"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`,
		`{"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		`{"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Berlin\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"c2","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		`[DONE]`,
	)
	rec := httptest.NewRecorder()
	p, c, err := relayTranslatedStream(rec, ProtoAnthropic, strings.NewReader(upstream), &UnifiedReq{Origin: ProtoAnthropic}, "deepseek-v4.1-flash-1214")
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	if p != 7 || c != 3 {
		t.Fatalf("usage = %d/%d", p, c)
	}
	evs := parseSSE(t, rec.Body.String())
	var names []string
	for _, ev := range evs {
		names = append(names, ev.Event)
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in %s", want, joined)
		}
	}
	if evs[0].Event != "message_start" {
		t.Fatalf("first event = %s", evs[0].Event)
	}
	var text strings.Builder
	var args strings.Builder
	var toolName, toolID string
	var toolIndex float64 = -1
	var stop string
	var outTk float64
	for _, ev := range evs {
		switch ev.Event {
		case "content_block_start":
			cb := ev.Data["content_block"].(map[string]any)
			if cb["type"] == "tool_use" {
				toolName = cb["name"].(string)
				toolID = cb["id"].(string)
				toolIndex = ev.Data["index"].(float64)
			}
		case "content_block_delta":
			d := ev.Data["delta"].(map[string]any)
			if d["type"] == "text_delta" {
				text.WriteString(d["text"].(string))
			}
			if d["type"] == "input_json_delta" {
				args.WriteString(d["partial_json"].(string))
			}
		case "message_delta":
			stop = ev.Data["delta"].(map[string]any)["stop_reason"].(string)
			outTk = ev.Data["usage"].(map[string]any)["output_tokens"].(float64)
		}
	}
	if text.String() != "Hi" {
		t.Fatalf("text = %q", text.String())
	}
	if toolName != "get_weather" || toolID != "call_9" || toolIndex != 1 {
		t.Fatalf("tool block = %s/%s idx %v", toolName, toolID, toolIndex)
	}
	if args.String() != `{"city":"Berlin"}` {
		t.Fatalf("args = %q", args.String())
	}
	if stop != "tool_use" || outTk != 3 {
		t.Fatalf("stop=%s outTk=%v", stop, outTk)
	}
}

func TestAnthropicStreamTextOnlyEndTurn(t *testing.T) {
	upstream := sseUpstream(
		`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":"B"},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`,
		`[DONE]`,
	)
	rec := httptest.NewRecorder()
	_, _, err := relayTranslatedStream(rec, ProtoAnthropic, strings.NewReader(upstream), &UnifiedReq{Origin: ProtoAnthropic}, "m")
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	raw := rec.Body.String()
	var text strings.Builder
	stop := ""
	for _, ev := range parseSSE(t, raw) {
		if ev.Event == "content_block_delta" {
			if d := ev.Data["delta"].(map[string]any); d["type"] == "text_delta" {
				text.WriteString(d["text"].(string))
			}
		}
		if ev.Event == "message_delta" {
			stop = ev.Data["delta"].(map[string]any)["stop_reason"].(string)
		}
		if ev.Event == "content_block_start" {
			if cb := ev.Data["content_block"].(map[string]any); cb["type"] != "text" {
				t.Fatalf("unexpected block: %+v", cb)
			}
		}
	}
	if text.String() != "AB" {
		t.Fatalf("text deltas = %q", text.String())
	}
	if stop != "end_turn" {
		t.Fatalf("stop_reason = %q, want end_turn", stop)
	}
}

func TestResponsesStreamEmptyUpstreamIsError(t *testing.T) {
	rec := httptest.NewRecorder()
	_, _, err := relayTranslatedStream(rec, ProtoResponses, strings.NewReader("data: [DONE]\n\n"), &UnifiedReq{Origin: ProtoResponses}, "m")
	if err == nil {
		t.Fatal("expected error for empty stream")
	}
}

func TestModelHelpers(t *testing.T) {
	if !modelStringIsEmpty([]byte(`{"input":"hi"}`)) {
		t.Fatal("missing model should be empty")
	}
	if !modelStringIsEmpty([]byte(`{"model":"  "}`)) {
		t.Fatal("blank model should be empty")
	}
	if modelStringIsEmpty([]byte(`{"model":"x"}`)) {
		t.Fatal("model x not empty")
	}
	out := withModel([]byte(`{"model":"","input":"hi"}`), "default-m")
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil || m["model"] != "default-m" || m["input"] != "hi" {
		t.Fatalf("withModel = %s (%v)", out, err)
	}
}
