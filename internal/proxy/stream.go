package proxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ---------- 请求补全小工具 ----------

// modelStringIsEmpty 判断请求体顶层 model 是否缺失/为空串。
func modelStringIsEmpty(body []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return false // 交给 Parse* 报合法 JSON 错误
	}
	raw, ok := m["model"]
	if !ok {
		return true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	return strings.TrimSpace(s) == ""
}

// withModel 仅替换顶层 model 字段，其余原样保留。
func withModel(body []byte, name string) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	m["model"] = mustJSON(name)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// ---------- 上游 OpenAI Chat SSE 解析 ----------

type chatToolDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatDelta struct {
	Role             string          `json:"role"`
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	ToolCalls        []chatToolDelta `json:"tool_calls"`
}

type chatChoice struct {
	Index        int       `json:"index"`
	Delta        chatDelta `json:"delta"`
	FinishReason *string   `json:"finish_reason"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chatChunk struct {
	ID      string       `json:"id"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage"`
	Error   *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// canTranslateStream 当前支持逐块翻译的跨协议流：
//   - OpenAI Responses 入口 → openai-chat 上游（Codex 的主路径）
//   - Anthropic Messages 入口 → openai-chat 上游（Claude Code / Pi 走 Chat 渠道时）
//
// 其它组合仍走旧的「非流 + 合成单块 SSE」兜底。
func canTranslateStream(origin, upstream string) bool {
	if upstream != ProtoChat {
		return false
	}
	return origin == ProtoResponses || origin == ProtoAnthropic
}

type streamSink interface {
	start()
	text(delta string)
	toolDelta(index int, id, name, args string)
	setUsage(promptTk, completionTk int)
	finish(reason string)
	end()
	fail(err error)
}

// relayTranslatedStream 读取上游 Chat SSE，逐块翻译成入口协议要求的 SSE。
// 返回上游 usage（若上游未在流里给出则为 0）。
func relayTranslatedStream(w http.ResponseWriter, origin string, body io.Reader, uni *UnifiedReq, displayName string) (int, int, error) {
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if fl != nil {
		fl.Flush()
	}
	var sink streamSink
	switch origin {
	case ProtoResponses:
		sink = &responsesStream{w: w, fl: fl, model: displayName, uni: uni, tools: map[int]*respToolBlock{}}
	case ProtoAnthropic:
		sink = &anthropicStream{w: w, fl: fl, model: displayName, tools: map[int]*anthToolBlock{}, textIdx: -1, inputEstimate: estimateInputTokens(uni)}
	}
	if sink == nil {
		return 0, 0, fmt.Errorf("不支持的流式翻译入口: %s", origin)
	}
	sink.start()

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var promptTk, completionTk int
	finishReason := ""
	gotChunk := false
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var ch chatChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			continue
		}
		gotChunk = true
		if ch.Error != nil && ch.Error.Message != "" {
			msg := ch.Error.Message
			if ch.Error.Type != "" {
				msg = ch.Error.Type + ": " + msg
			}
			err := fmt.Errorf("上游流式错误: %s", msg)
			sink.fail(err)
			return promptTk, completionTk, err
		}
		if ch.Usage != nil {
			promptTk, completionTk = ch.Usage.PromptTokens, ch.Usage.CompletionTokens
			sink.setUsage(promptTk, completionTk)
		}
		for _, choice := range ch.Choices {
			if choice.Index != 0 {
				continue
			}
			if choice.Delta.Content != "" {
				sink.text(choice.Delta.Content)
			}
			for _, tc := range choice.Delta.ToolCalls {
				sink.toolDelta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
				sink.finish(finishReason)
			}
		}
	}
	if err := sc.Err(); err != nil {
		sink.fail(err)
		return promptTk, completionTk, err
	}
	if !gotChunk {
		// 上游返回 200 + text/event-stream 却一个有效 chunk 都没有：当空响应失败处理，
		// 不再合成「成功但没内容」。
		err := fmt.Errorf("上游流式响应为空（没有任何有效 chunk）")
		sink.fail(err)
		return 0, 0, err
	}
	sink.end()
	return promptTk, completionTk, nil
}

// estimateInputTokens 粗略估算输入规模，仅用于 Anthropic message_start 的初始
// input_tokens（上游 usage 通常要到末尾才知道）。不影响计费/记账。
func estimateInputTokens(uni *UnifiedReq) int {
	if uni == nil {
		return 0
	}
	n := len(uni.System) + len(uni.RawBody)
	if n <= 0 {
		return 0
	}
	return n / 4
}

func writeSSE(w http.ResponseWriter, fl http.Flusher, event string, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	if fl != nil {
		fl.Flush()
	}
}

// ---------- Anthropic Messages 流式翻译 ----------

type anthToolBlock struct {
	index  int
	id     string
	name   string
	args   strings.Builder
	closed bool
}

type anthropicStream struct {
	w             http.ResponseWriter
	fl            http.Flusher
	model         string
	inputEstimate int
	nextIndex     int
	textIdx       int // -1 表示当前没有打开的文本块
	tools         map[int]*anthToolBlock
	toolOrder     []int
	finishReason  string
	promptTk      int
	completionTk  int
	ended         bool
}

func (s *anthropicStream) start() {
	writeSSE(s.w, s.fl, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": "msg_hub", "type": "message", "role": "assistant", "model": s.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": s.inputEstimate, "output_tokens": 0},
		},
	})
}

func (s *anthropicStream) setUsage(p, c int) { s.promptTk, s.completionTk = p, c }

func (s *anthropicStream) openText() {
	if s.textIdx >= 0 {
		return
	}
	idx := s.nextIndex
	s.nextIndex++
	s.textIdx = idx
	writeSSE(s.w, s.fl, "content_block_start", map[string]any{
		"type": "content_block_start", "index": idx,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
}

func (s *anthropicStream) closeText() {
	if s.textIdx < 0 {
		return
	}
	writeSSE(s.w, s.fl, "content_block_stop", map[string]any{"type": "content_block_stop", "index": s.textIdx})
	s.textIdx = -1
}

func (s *anthropicStream) text(delta string) {
	if delta == "" {
		return
	}
	// 正常顺序是文本在前、工具在后；若工具之后又来文本，先关掉未完成的工具块，
	// 保持 Anthropic「内容块顺序开合」的约束。
	for _, idx := range s.toolOrder {
		if b := s.tools[idx]; b != nil && !b.closed {
			s.closeTool(b)
		}
	}
	s.openText()
	writeSSE(s.w, s.fl, "content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.textIdx,
		"delta": map[string]any{"type": "text_delta", "text": delta},
	})
}

func (s *anthropicStream) closeTool(b *anthToolBlock) {
	if b == nil || b.closed {
		return
	}
	writeSSE(s.w, s.fl, "content_block_stop", map[string]any{"type": "content_block_stop", "index": b.index})
	b.closed = true
}

func (s *anthropicStream) toolDelta(index int, id, name, args string) {
	s.closeText()
	b := s.tools[index]
	if b == nil {
		if id == "" {
			id = fmt.Sprintf("call_hub_%d", index)
		}
		if name == "" {
			name = "tool"
		}
		b = &anthToolBlock{index: s.nextIndex, id: id, name: name}
		s.nextIndex++
		s.tools[index] = b
		s.toolOrder = append(s.toolOrder, index)
		writeSSE(s.w, s.fl, "content_block_start", map[string]any{
			"type": "content_block_start", "index": b.index,
			"content_block": map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": map[string]any{}},
		})
	}
	if args != "" {
		b.args.WriteString(args)
		writeSSE(s.w, s.fl, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": b.index,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
		})
	}
}

func (s *anthropicStream) finish(reason string) { s.finishReason = reason }

func (s *anthropicStream) end() {
	if s.ended {
		return
	}
	s.ended = true
	s.closeText()
	for _, idx := range s.toolOrder {
		s.closeTool(s.tools[idx])
	}
	if s.nextIndex == 0 {
		// 上游没有给任何文本/工具：仍给一个合法的空文本块，避免客户端卡在空消息上。
		s.openText()
		s.closeText()
	}
	stop := anthropicStop(s.finishReason)
	if len(s.toolOrder) > 0 {
		stop = "tool_use"
	}
	writeSSE(s.w, s.fl, "message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": s.completionTk},
	})
	writeSSE(s.w, s.fl, "message_stop", map[string]any{"type": "message_stop"})
}

func (s *anthropicStream) fail(err error) {
	writeSSE(s.w, s.fl, "error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": err.Error()},
	})
}

// ---------- OpenAI Responses 流式翻译 ----------

type respToolBlock struct {
	upstreamIndex int
	outputIndex   int
	id            string
	rawName       string
	name          string
	namespace     string
	args          strings.Builder
	started       bool
	closed        bool
}

type respOutItem struct {
	outputIndex int
	item        map[string]any
}

type responsesStream struct {
	w            http.ResponseWriter
	fl           http.Flusher
	model        string
	uni          *UnifiedReq
	nextOutput   int
	messageOpen  bool
	messageIndex int
	messageID    string
	messageText  strings.Builder
	tools        map[int]*respToolBlock
	toolOrder    []int
	items        []respOutItem
	finishReason string
	promptTk     int
	completionTk int
	ended        bool
}

func (s *responsesStream) start() {
	writeSSE(s.w, s.fl, "response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id": "resp_hub", "object": "response", "created_at": time.Now().Unix(),
			"status": "in_progress", "model": s.model, "output": []any{},
		},
	})
}

func (s *responsesStream) setUsage(p, c int) { s.promptTk, s.completionTk = p, c }

func (s *responsesStream) ensureMessage() {
	if s.messageOpen {
		return
	}
	s.messageIndex = s.nextOutput
	s.nextOutput++
	s.messageID = fmt.Sprintf("msg_hub_%d", s.messageIndex)
	s.messageOpen = true
	writeSSE(s.w, s.fl, "response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": s.messageIndex,
		"item": map[string]any{"type": "message", "id": s.messageID, "role": "assistant", "status": "in_progress", "content": []any{}},
	})
	writeSSE(s.w, s.fl, "response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": s.messageID,
		"output_index": s.messageIndex, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

func (s *responsesStream) text(delta string) {
	if delta == "" {
		return
	}
	s.ensureMessage()
	s.messageText.WriteString(delta)
	writeSSE(s.w, s.fl, "response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": s.messageID,
		"output_index": s.messageIndex, "content_index": 0, "delta": delta,
	})
}

func (s *responsesStream) closeMessage() {
	if !s.messageOpen {
		return
	}
	text := s.messageText.String()
	writeSSE(s.w, s.fl, "response.output_text.done", map[string]any{
		"type": "response.output_text.done", "item_id": s.messageID,
		"output_index": s.messageIndex, "content_index": 0, "text": text,
	})
	part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	writeSSE(s.w, s.fl, "response.content_part.done", map[string]any{
		"type": "response.content_part.done", "item_id": s.messageID,
		"output_index": s.messageIndex, "content_index": 0, "part": part,
	})
	item := map[string]any{
		"type": "message", "id": s.messageID, "role": "assistant", "status": "completed",
		"content": []any{part},
	}
	writeSSE(s.w, s.fl, "response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": s.messageIndex, "item": item,
	})
	s.items = append(s.items, respOutItem{outputIndex: s.messageIndex, item: item})
	s.messageOpen = false
}

func (s *responsesStream) startTool(b *respToolBlock) {
	if b.started {
		return
	}
	if b.id == "" {
		b.id = fmt.Sprintf("call_hub_%d", b.outputIndex)
	}
	name, ns := b.rawName, ""
	if a, ok := s.uni.ToolAlias[b.rawName]; ok {
		name, ns = a.Name, a.Namespace
	}
	if name == "" {
		name = "tool"
	}
	b.name, b.namespace = name, ns
	b.started = true
	item := map[string]any{
		"type": "function_call", "id": b.id, "call_id": b.id, "name": name,
		"arguments": "", "status": "in_progress",
	}
	if ns != "" {
		item["namespace"] = ns
	}
	writeSSE(s.w, s.fl, "response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": b.outputIndex, "item": item,
	})
	if b.args.Len() > 0 {
		writeSSE(s.w, s.fl, "response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": b.id,
			"output_index": b.outputIndex, "delta": b.args.String(),
		})
	}
}

func (s *responsesStream) toolDelta(index int, id, name, args string) {
	if s.messageOpen {
		s.closeMessage()
	}
	b := s.tools[index]
	if b == nil {
		b = &respToolBlock{upstreamIndex: index, outputIndex: s.nextOutput, id: id, rawName: name}
		s.nextOutput++
		s.tools[index] = b
		s.toolOrder = append(s.toolOrder, index)
	} else {
		if b.id == "" && id != "" {
			b.id = id
		}
		if b.rawName == "" && name != "" {
			b.rawName = name
		}
	}
	if !b.started {
		b.args.WriteString(args)
		if b.rawName != "" {
			s.startTool(b)
		}
		return
	}
	if args != "" {
		b.args.WriteString(args)
		writeSSE(s.w, s.fl, "response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": b.id,
			"output_index": b.outputIndex, "delta": args,
		})
	}
}

func (s *responsesStream) finish(reason string) { s.finishReason = reason }

func (s *responsesStream) closeTools() {
	for _, idx := range s.toolOrder {
		b := s.tools[idx]
		if b == nil || b.closed {
			continue
		}
		if !b.started {
			s.startTool(b)
		}
		args := b.args.String()
		writeSSE(s.w, s.fl, "response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "item_id": b.id,
			"output_index": b.outputIndex, "arguments": args,
		})
		item := map[string]any{
			"type": "function_call", "id": b.id, "call_id": b.id, "name": b.name,
			"arguments": args, "status": "completed",
		}
		if b.namespace != "" {
			item["namespace"] = b.namespace
		}
		writeSSE(s.w, s.fl, "response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": b.outputIndex, "item": item,
		})
		s.items = append(s.items, respOutItem{outputIndex: b.outputIndex, item: item})
		b.closed = true
	}
}

func (s *responsesStream) end() {
	if s.ended {
		return
	}
	s.ended = true
	s.closeMessage()
	s.closeTools()
	if len(s.items) == 0 {
		// 空回复也给一个合法的 completed message，避免 Codex 解析空 output 出错。
		s.ensureMessage()
		s.closeMessage()
	}
	sort.SliceStable(s.items, func(i, j int) bool { return s.items[i].outputIndex < s.items[j].outputIndex })
	output := make([]any, 0, len(s.items))
	for _, it := range s.items {
		output = append(output, it.item)
	}
	writeSSE(s.w, s.fl, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": "resp_hub", "object": "response", "created_at": time.Now().Unix(),
			"status": "completed", "model": s.model, "output": output,
			// Codex CLI 硬性要求 total_tokens
			"usage": map[string]any{
				"input_tokens": s.promptTk, "output_tokens": s.completionTk,
				"total_tokens": s.promptTk + s.completionTk,
			},
		},
	})
}

func (s *responsesStream) fail(err error) {
	writeSSE(s.w, s.fl, "error", map[string]any{"type": "error", "message": err.Error()})
}
