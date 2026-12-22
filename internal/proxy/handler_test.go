package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeDeps struct {
	refs        map[string][]ModelRef
	defaultName string
	allowed     []int64
	hasACL      bool
	usage       []string
}

func (f *fakeDeps) AgentByToken(plain string) (int64, bool) {
	if plain == "tok" {
		return 1, true
	}
	return 0, false
}
func (f *fakeDeps) AllowedModels(aid int64) ([]int64, bool) { return f.allowed, f.hasACL }
func (f *fakeDeps) DefaultModelFor(aid int64) (int64, bool) { return 0, false }
func (f *fakeDeps) DefaultModelName(aid int64) (string, bool) {
	return f.defaultName, f.defaultName != ""
}
func (f *fakeDeps) FindModel(name string) ([]ModelRef, error) { return f.refs[name], nil }
func (f *fakeDeps) DecryptKey(enc string) (string, error)     { return enc, nil }
func (f *fakeDeps) RecordUsage(agentID int64, modelName string, channelID int64, p, c, lat, status int, errMsg string) {
	f.usage = append(f.usage, modelName+":"+errMsg)
}

func chatUpstream(t *testing.T, hits *int, gotBody *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		b, _ := io.ReadAll(r.Body)
		*gotBody = string(b)
		if strings.Contains(*gotBody, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	}))
}

func TestSameProtocolPreferredOverLowerPriorityChannel(t *testing.T) {
	chatHits, anthHits := 0, 0
	var anthBody string
	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatHits++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"from-chat"},"finish_reason":"stop"}]}`)
	}))
	defer chatSrv.Close()
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthHits++
		b, _ := io.ReadAll(r.Body)
		anthBody = string(b)
		if r.URL.Path != "/v1/messages" {
			t.Errorf("anthropic upstream path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","content":[{"type":"text","text":"from-anthropic"}],"stop_reason":"end_turn","usage":{"input_tokens":4,"output_tokens":1}}`)
	}))
	defer anthSrv.Close()
	d := &fakeDeps{refs: map[string][]ModelRef{"M": {
		{ModelRowID: 1, ChannelID: 5, UpstreamID: "M", DisplayName: "M", Protocol: ProtoChat, BaseURL: chatSrv.URL, APIKeyEnc: "k1"},
		{ModelRowID: 2, ChannelID: 6, UpstreamID: "M", DisplayName: "M", Protocol: ProtoAnthropic, BaseURL: anthSrv.URL, APIKeyEnc: "k2"},
	}}}
	h := &Handler{D: d}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"M","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeMessages(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if chatHits != 0 || anthHits != 1 {
		t.Fatalf("hits chat=%d anth=%d body=%s", chatHits, anthHits, rec.Body.String())
	}
	if !strings.Contains(anthBody, `"model":"M"`) {
		t.Fatalf("upstream body = %s", anthBody)
	}
	if !strings.Contains(rec.Body.String(), "from-anthropic") {
		t.Fatalf("response = %s", rec.Body.String())
	}
}

func TestDefaultModelInjectedWhenMissing(t *testing.T) {
	hits := 0
	var gotBody string
	srv := chatUpstream(t, &hits, &gotBody)
	defer srv.Close()
	d := &fakeDeps{
		refs:        map[string][]ModelRef{"def-model": {{ModelRowID: 7, ChannelID: 1, UpstreamID: "up-def", DisplayName: "def-model", Protocol: ProtoChat, BaseURL: srv.URL, APIKeyEnc: "k"}}},
		defaultName: "def-model",
	}
	h := &Handler{D: d}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeChat(rec, req)
	if rec.Code != 200 || hits != 1 {
		t.Fatalf("status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
	}
	if !strings.Contains(gotBody, `"model":"up-def"`) {
		t.Fatalf("upstream body = %s", gotBody)
	}
}

func TestACLFilteringAppliedBeforeRouting(t *testing.T) {
	hits1, hits2 := 0, 0
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits1++ }))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"allowed"},"finish_reason":"stop"}]}`)
	}))
	defer srv2.Close()
	d := &fakeDeps{
		refs: map[string][]ModelRef{"M": {
			{ModelRowID: 1, ChannelID: 1, UpstreamID: "M", DisplayName: "M", Protocol: ProtoChat, BaseURL: srv1.URL, APIKeyEnc: "k"},
			{ModelRowID: 2, ChannelID: 2, UpstreamID: "M", DisplayName: "M", Protocol: ProtoChat, BaseURL: srv2.URL, APIKeyEnc: "k"},
		}},
		allowed: []int64{2}, hasACL: true,
	}
	h := &Handler{D: d}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"M","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeChat(rec, req)
	if rec.Code != 200 || hits1 != 0 || hits2 != 1 {
		t.Fatalf("status=%d hits1=%d hits2=%d body=%s", rec.Code, hits1, hits2, rec.Body.String())
	}
	if len(d.usage) != 1 || !strings.HasPrefix(d.usage[0], "M:") {
		t.Fatalf("usage = %v", d.usage)
	}
}

func TestCrossProtocolAnthropicRequestGetsTranslatedStream(t *testing.T) {
	hits := 0
	var gotBody string
	srv := chatUpstream(t, &hits, &gotBody)
	defer srv.Close()
	d := &fakeDeps{refs: map[string][]ModelRef{"deepseek-v4.1-flash-1214": {
		{ModelRowID: 24, ChannelID: 7, UpstreamID: "deepseek-v4.1-flash-1214", DisplayName: "deepseek-v4.1-flash-1214", Protocol: ProtoChat, BaseURL: srv.URL, APIKeyEnc: "k"},
	}}}
	h := &Handler{D: d}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek-v4.1-flash-1214","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeMessages(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(gotBody, `"stream":true`) {
		t.Fatalf("upstream was not streamed: %s", gotBody)
	}
	body := rec.Body.String()
	evs := parseSSE(t, body)
	seen := map[string]bool{}
	gotText := ""
	for _, ev := range evs {
		seen[ev.Event] = true
		if ev.Event == "content_block_delta" {
			if d, ok := ev.Data["delta"].(map[string]any); ok && d["type"] == "text_delta" {
				gotText += d["text"].(string)
			}
		}
	}
	if !seen["message_start"] || !seen["message_stop"] || gotText != "ok" {
		t.Fatalf("translated stream missing events: %s", body)
	}
	if len(d.usage) != 1 || !strings.HasPrefix(d.usage[0], "deepseek-v4.1-flash-1214:") {
		t.Fatalf("usage = %v", d.usage)
	}
	// usage 应从上游流尾读出并记到 message_delta
	var last map[string]any
	for _, ev := range evs {
		if ev.Event == "message_delta" {
			last = ev.Data
		}
	}
	if last == nil {
		t.Fatal("no message_delta")
	}
	if last["usage"].(map[string]any)["output_tokens"].(float64) != 1 {
		t.Fatalf("message_delta usage = %+v", last["usage"])
	}
	_ = json.Valid
}
