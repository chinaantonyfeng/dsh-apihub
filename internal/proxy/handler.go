package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Deps 处理器依赖（由 main 注入，避免循环依赖）。
type Deps interface {
	// AgentByToken 令牌 → 席位 ID
	AgentByToken(plain string) (int64, bool)
	// AllowedModels 席位可用模型 ID；第二返回 false 表示未设 ACL（全可用）
	AllowedModels(agentID int64) ([]int64, bool)
	// DefaultModelFor 席位默认模型 ID
	DefaultModelFor(agentID int64) (int64, bool)
	// DefaultModelName 席位默认模型的显示名（请求未带 model 时补上）
	DefaultModelName(agentID int64) (string, bool)
	// FindModel 按模型名（上游名或显示名）找候选渠道（已按优先级排序）
	FindModel(name string) ([]ModelRef, error)
	// DecryptKey 解密上游 key
	DecryptKey(enc string) (string, error)
	// RecordUsage 记录用量
	RecordUsage(agentID int64, modelName string, channelID int64, promptTk, completionTk, latencyMs, status int, errMsg string)
}

// ModelRef 一个可用模型 + 其渠道信息。
type ModelRef struct {
	ModelRowID  int64
	ChannelID   int64
	UpstreamID  string // 上游真实模型名
	DisplayName string
	Protocol    string // openai-chat | openai-responses | anthropic | gemini
	BaseURL     string
	APIKeyEnc   string
}

// Handler 统一的转发入口。
type Handler struct {
	D Deps
}

const (
	ProtoChat      = "openai-chat"
	ProtoResponses = "openai-responses"
	ProtoAnthropic = "anthropic"
	ProtoGemini    = "gemini"
)

// ServeChat /v1/chat/completions
func (h *Handler) ServeChat(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, ProtoChat)
}

// ServeResponses /v1/responses
func (h *Handler) ServeResponses(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, ProtoResponses)
}

// ServeMessages /v1/messages
func (h *Handler) ServeMessages(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, ProtoAnthropic)
}

// serve 主体流程：鉴权 → 解析 → 选渠道 → 转发（含 failover）
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, origin string) {
	start := time.Now()
	if r.Method != http.MethodPost {
		jsonErr(w, 405, "method_not_allowed", "只接受 POST")
		return
	}
	agentID, ok := h.auth(r)
	if !ok {
		jsonErr(w, 401, "invalid_api_key", "令牌无效或已吊销，请到「模型枢纽」核对")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	r.Body.Close()
	if err != nil {
		jsonErr(w, 400, "read_error", "读请求体失败: "+err.Error())
		return
	}
	// 请求没带 model 时用该席位的默认模型补上（以前这里取了默认 id 又丢掉，
	// 而 Parse* 又强制 model 非空，导致「默认模型」形同虚设）。
	if modelStringIsEmpty(body) {
		if name, has := h.D.DefaultModelName(agentID); has && name != "" {
			body = withModel(body, name)
		}
	}

	var uni *UnifiedReq
	switch origin {
	case ProtoChat:
		uni, err = ParseOpenAIChat(body)
	case ProtoResponses:
		uni, err = ParseResponses(body)
	case ProtoAnthropic:
		uni, err = ParseAnthropic(body)
	}
	if err != nil {
		jsonErr(w, 400, "bad_request", err.Error())
		return
	}

	// 模型解析：客户端给的可能是显示名，若无则用席位默认
	name := uni.Model
	refs, err := h.D.FindModel(name)
	if err != nil || len(refs) == 0 {
		jsonErr(w, 404, "model_not_found", fmt.Sprintf("模型 %q 未在「模型枢纽」注册", name))
		return
	}

	// ACL 过滤
	allowed, hasACL := h.D.AllowedModels(agentID)
	if hasACL {
		filtered := refs[:0]
		for _, rf := range refs {
			for _, id := range allowed {
				if id == rf.ModelRowID {
					filtered = append(filtered, rf)
					break
				}
			}
		}
		if len(filtered) == 0 {
			h.D.RecordUsage(agentID, name, 0, 0, 0, int(time.Since(start).Milliseconds()), 403, "ACL 拒绝")
			jsonErr(w, 403, "model_not_allowed",
				fmt.Sprintf("本席位无权限使用模型 %q，请联系管理员在「模型枢纽」勾选", name))
			return
		}
		refs = filtered
	}
	// 同协议优先：同一模型同时登记了原生 Anthropic 渠道与 Chat 渠道时，
	// Claude/Pi 的 /v1/messages 应优先走 anthropic 渠道原样直通，而不是按
	// priority 先撞上 chat 渠道再做跨协议转换；反之 chat 入口优先 chat 渠道。
	// 同协议组内保持渠道 priority 顺序（稳定排序）。
	sort.SliceStable(refs, func(i, j int) bool {
		return refs[i].Protocol == origin && refs[j].Protocol != origin
	})

	// 逐个渠道尝试（failover）
	var lastErr error
	for _, rf := range refs {
		err = h.tryChannel(w, r, uni, origin, rf, agentID, start)
		if err == nil {
			return
		}
		lastErr = err
		// 已把响应写出去了就不能再切渠道
		if isWritten(w) {
			h.D.RecordUsage(agentID, name, rf.ChannelID, 0, 0, int(time.Since(start).Milliseconds()), 500, err.Error())
			return
		}
	}
	h.D.RecordUsage(agentID, name, 0, 0, 0, int(time.Since(start).Milliseconds()), 502, errText(lastErr))
	jsonErr(w, 502, "upstream_failed", "所有渠道都失败: "+errText(lastErr))
}

func errText(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// written 判断响应是否已经开始写出。
func isWritten(w http.ResponseWriter) bool {
	type flusher interface{ Written() bool }
	if x, ok := w.(flusher); ok {
		return x.Written()
	}
	return false
}

// tryChannel 针对单个渠道发起一次转发。
func (h *Handler) tryChannel(w http.ResponseWriter, r *http.Request,
	uni *UnifiedReq, origin string, rf ModelRef, agentID int64, start time.Time) error {

	upstreamProto := rf.Protocol
	keyEnc := rf.APIKeyEnc
	key, err := h.D.DecryptKey(keyEnc)
	if err != nil {
		return fmt.Errorf("渠道 %d 的 key 解密失败: %w", rf.ChannelID, err)
	}

	sameProtocol := origin == upstreamProto

	// 构造上游 URL 与请求体
	var upstreamURL string
	var reqBody []byte
	var extraHeader map[string]string

	switch upstreamProto {
	case ProtoChat:
		upstreamURL = strings.TrimRight(rf.BaseURL, "/") + "/chat/completions"
		if sameProtocol {
			reqBody = rewriteModel(uni.RawBody, rf.UpstreamID)
		} else {
			reqBody, err = uni.ToOpenAIChat(rf.UpstreamID)
		}
	case ProtoResponses:
		upstreamURL = strings.TrimRight(rf.BaseURL, "/") + "/responses"
		if sameProtocol {
			reqBody = rewriteModel(uni.RawBody, rf.UpstreamID)
		} else {
			reqBody, err = uni.ToResponses(rf.UpstreamID)
		}
	case ProtoAnthropic:
		upstreamURL = strings.TrimRight(rf.BaseURL, "/") + "/v1/messages"
		if strings.Contains(rf.BaseURL, "/v1") {
			upstreamURL = strings.TrimRight(rf.BaseURL, "/") + "/messages"
		}
		if sameProtocol {
			reqBody = rewriteModel(uni.RawBody, rf.UpstreamID)
		} else {
			reqBody, err = uni.ToAnthropic(rf.UpstreamID)
		}
		extraHeader = map[string]string{"anthropic-version": "2023-06-01"}
	default:
		return fmt.Errorf("渠道协议 %q 暂不支持", upstreamProto)
	}
	if err != nil {
		return err
	}

	// 跨协议流式：Responses/Anthropic → Chat 走逐块翻译的真流式；
	// 其余组合仍沿用「降级非流 + 合成单块 SSE」的兜底。
	crossStream := uni.Stream && !sameProtocol
	translateStream := crossStream && canTranslateStream(origin, upstreamProto)
	if crossStream && !translateStream {
		reqBody = setStream(reqBody, false)
	}

	// 剥空 tools：MiniMax 上游拒收 "tools":[]（400 invalid params,
	// function is empty 2013）。Codex/部分 CLI 会话里恒带空 tools 数组，
	// 中转层替下游清掉，这就是枢纽该干的兼容活（2026-12-18 实测）。
	reqBody = sanitizeTools(reqBody, rf.BaseURL)
	reqBody = flattenToolsToNested(reqBody)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, strings.NewReader(string(reqBody)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "dsh-apihub/1.0")
	for k, v := range extraHeader {
		req.Header.Set(k, v)
	}
	// Anthropic 老接口也认 x-api-key
	if upstreamProto == ProtoAnthropic {
		req.Header.Set("x-api-key", key)
	}
	// 透传部分客户端头
	// anthropic-beta：prompt cache（cache_control）/ interleaved thinking 的特性开关，
	// 部分上游要求保留，丢了会多轮 400 Invalid thinking block。
	for _, k := range []string{"Anthropic-Beta", "anthropic-beta", "OpenAI-Beta"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := Do(req)
	// 上游瞬时故障（503 service_unavailable / 429）短暂重试，避免整轮直接失败。
	// 部分上游 503 是瞬时的，几百毫秒后即可恢复；旧代码一次都没重试。
	for attempt := 0; ; attempt++ {
		var ue *UpstreamError
		if err == nil || !errors.As(err, &ue) || (ue.Status != 503 && ue.Status != 429) || attempt >= 2 {
			break
		}
		time.Sleep(time.Duration(300*(attempt+1)) * time.Millisecond)
		rc, gerr := req.GetBody()
		if gerr != nil {
			break
		}
		req2 := req.Clone(req.Context())
		req2.Body = rc
		resp, err = Do(req2)
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	lat := int(time.Since(start).Milliseconds())

	// 1) 同协议 → 原样透传（流式逐块刷出）
	if sameProtocol {
		CopyHeader(w.Header(), resp.Header, "Content-Type", "Cache-Control", "X-Request-Id")
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(resp.StatusCode)
		fl, _ := w.(http.Flusher)
		buf := make([]byte, 32*1024)
		var promptTk, compTk int

		if uni.Stream {
			// 流式：usage 常在末尾单独一块，必须保留尾部缓冲持续嗅探
			var tail []byte // 只留最近 32KB，足够覆盖一个 usage 块
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return werr
					}
					if fl != nil {
						fl.Flush()
					}
					tail = append(tail, buf[:n]...)
					if len(tail) > 32*1024 {
						tail = tail[len(tail)-32*1024:]
					}
					if p, c, ok := sniffUsage(tail); ok {
						promptTk, compTk = p, c
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					return rerr
				}
			}
		} else {
			// 非流式：先读全量取 usage，再原样写出
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			if rerr != nil {
				return rerr
			}
			if ph, pc, ok := sniffTokens(raw); ok {
				promptTk, compTk = ph, pc
			}
			if _, werr := w.Write(raw); werr != nil {
				return werr
			}
			if fl != nil {
				fl.Flush()
			}
		}
		h.D.RecordUsage(agentID, rf.DisplayName, rf.ChannelID, promptTk, compTk, lat, resp.StatusCode, "")
		return nil
	}

	// 2) 跨协议：读全量后转换
	if translateStream && IsEventStream(resp.Header) {
		promptTk, compTk, terr := relayTranslatedStream(w, origin, resp.Body, uni, rf.DisplayName)
		resp.Body.Close()
		if terr != nil {
			return terr
		}
		h.D.RecordUsage(agentID, rf.DisplayName, rf.ChannelID, promptTk, compTk, int(time.Since(start).Milliseconds()), 200, "")
		return nil
	}
	var unified *UnifiedResp
	for attempt := 0; ; attempt++ {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if rerr != nil {
			return rerr
		}
		unified, err = h.convertToUnified(raw, upstreamProto, origin)
		if err != nil {
			return err
		}
		if !isEmptyUnified(unified) {
			break
		}
		// ★ 部分上游偶尔会回 HTTP 200 空壳（无正文、无工具调用、0 token）。
		//   若直接合成空 SSE 当成功交给 CLI，CLI 就会「已完成但没输出」。
		//   这里先在渠道内重试一次；仍为空就当渠道失败，交给上层 failover / 502，
		//   绝不合成空成功。
		if attempt >= 1 {
			return fmt.Errorf("上游返回空响应（HTTP 200 但无正文、无工具调用、0 token）")
		}
		time.Sleep(300 * time.Millisecond)
		rc, gerr := req.GetBody()
		if gerr != nil {
			return fmt.Errorf("上游返回空响应，且无法重试: %w", gerr)
		}
		req2 := req.Clone(req.Context())
		req2.Body = rc
		resp.Body.Close()
		resp, err = Do(req2)
		if err != nil {
			return err
		}
	}
	resp.Body.Close()
	// 回程还原 Codex namespace 工具身份（请求侧已把 namespace 容器展平成 NS__name）
	unified.ToolAlias = uni.ToolAlias

	if crossStream {
		// 合成 SSE（单 delta，协议合法）
		writeSynthesizedStream(w, origin, unified, rf.DisplayName, rf.UpstreamID)
	} else {
		writeConverted(w, origin, unified, rf.DisplayName, rf.UpstreamID)
	}
	h.D.RecordUsage(agentID, rf.DisplayName, rf.ChannelID, unified.PromptTk, unified.CompletionTk, lat, 200, "")
	return nil
}

// convertToUnified 把上游原始响应转成统一结构。
func (h *Handler) convertToUnified(raw []byte, upProto, origin string) (*UnifiedResp, error) {
	switch upProto {
	case ProtoChat, ProtoResponses:
		return ParseOpenAIResp(raw)
	case ProtoAnthropic:
		var r struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StopReason string `json:"stop_reason"`
			Usage      struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		u := &UnifiedResp{PromptTk: r.Usage.InputTokens, CompletionTk: r.Usage.OutputTokens, Raw: raw}
		var b strings.Builder
		for _, c := range r.Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		u.Text = b.String()
		u.FinishReason = r.StopReason
		return u, nil
	}
	return nil, fmt.Errorf("上游协议 %q 无法解析", upProto)
}

// isEmptyUnified 判断跨协议转出来的响应是不是「HTTP 200 空壳」：
// 没有正文、没有工具调用、用量也全是 0（实测）。
func isEmptyUnified(u *UnifiedResp) bool {
	if u == nil {
		return true
	}
	if strings.TrimSpace(u.Text) != "" {
		return false
	}
	tc := strings.TrimSpace(string(u.ToolCalls))
	if tc != "" && tc != "null" && tc != "[]" {
		return false
	}
	return u.PromptTk == 0 && u.CompletionTk == 0
}

// writeConverted 输出非流式转换结果。
func writeConverted(w http.ResponseWriter, origin string, u *UnifiedResp, displayName, upstreamID string) {
	var body []byte
	var ctype = "application/json"
	switch origin {
	case ProtoChat:
		body = BuildOpenAIChatResp(u, displayName)
	case ProtoResponses:
		body = BuildResponsesResp(u, displayName)
	case ProtoAnthropic:
		body = BuildAnthropicResp(u, displayName)
	}
	w.Header().Set("Content-Type", ctype)
	w.WriteHeader(200)
	w.Write(body)
}

// writeSynthesizedStream 合成 SSE（跨协议降级时用）。
func writeSynthesizedStream(w http.ResponseWriter, origin string, u *UnifiedResp, displayName, upstreamID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)

	// 工具调用（跨协议统一形态：OpenAI tool_calls JSON）
	var tcs []map[string]any
	if len(u.ToolCalls) > 0 && string(u.ToolCalls) != "null" {
		var raw []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		if json.Unmarshal(u.ToolCalls, &raw) == nil {
			for i, tc := range raw {
				tcs = append(tcs, map[string]any{
					"index": i, "id": tc.ID, "type": "function",
					"function": map[string]any{"name": tc.Function.Name, "arguments": tc.Function.Arguments},
				})
			}
		}
	}

	switch origin {
	case ProtoChat:
		delta := map[string]any{"role": "assistant"}
		if u.Text != "" {
			delta["content"] = u.Text
		}
		if len(tcs) > 0 {
			delta["tool_calls"] = tcs
		}
		chunk := map[string]any{
			"id": "chatcmpl-hub", "object": "chat.completion.chunk", "created": time.Now().Unix(),
			"model":   displayName,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		finReason := "stop"
		if len(tcs) > 0 {
			finReason = "tool_calls"
		}
		fin := map[string]any{"id": "chatcmpl-hub", "object": "chat.completion.chunk", "created": time.Now().Unix(),
			"model": displayName, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finReason}}}
		ub, _ := json.Marshal(map[string]any{"id": "chatcmpl-hub", "object": "chat.completion.chunk",
			"model": displayName, "choices": []any{}, "usage": map[string]any{
				"prompt_tokens": u.PromptTk, "completion_tokens": u.CompletionTk, "total_tokens": u.PromptTk + u.CompletionTk}})
		finB, _ := json.Marshal(fin)
		fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", finB, ub)
	case ProtoAnthropic:
		fmt.Fprintf(w, "event: message_start\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "message_start", "message": map[string]any{
				"id": "msg_hub", "type": "message", "role": "assistant", "model": displayName,
				"content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": u.PromptTk, "output_tokens": 0}}}))
		idx := 0
		// 文本块（有文本才发）
		if u.Text != "" {
			fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_start", "index": idx,
					"content_block": map[string]any{"type": "text", "text": ""}}))
			fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_delta", "index": idx,
					"delta": map[string]any{"type": "text_delta", "text": u.Text}}))
			fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_stop", "index": idx}))
			idx++
		}
		// 工具块：每个 tool_call 一个 tool_use 块（Claude 靠它驱动工具循环，绝不能丢）
		for _, tc := range tcs {
			fn, _ := tc["function"].(map[string]any)
			var args any = map[string]any{}
			if s2, ok := fn["arguments"].(string); ok && s2 != "" {
				var m2 map[string]any
				if json.Unmarshal([]byte(s2), &m2) == nil {
					args = m2
				}
			}
			fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_start", "index": idx,
					"content_block": map[string]any{"type": "tool_use", "id": tc["id"],
						"name": fn["name"], "input": map[string]any{}}}))
			fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_delta", "index": idx,
					"delta": map[string]any{"type": "input_json_delta",
						"partial_json": mustJSONStr(args)}}))
			fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "content_block_stop", "index": idx}))
			idx++
		}
		stop := anthropicStop(u.FinishReason)
		if len(tcs) > 0 {
			stop = "tool_use"
		}
		fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "message_delta",
				"delta": map[string]any{"stop_reason": stop},
				"usage": map[string]any{"output_tokens": u.CompletionTk}}))
		fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", mustJSONStr(map[string]any{"type": "message_stop"}))
	case ProtoResponses:
		fmt.Fprintf(w, "event: response.created\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.created", "response": map[string]any{
				"id": "resp_hub", "object": "response", "status": "in_progress", "model": displayName,
				"output": []any{}}}))
		// Codex 需要先看到 output_item.added 才会认后续 delta，
		// 否则报 "OutputTextDelta without active item" 并丢弃文本。
		fmt.Fprintf(w, "event: response.output_item.added\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.output_item.added", "output_index": 0,
				"item": map[string]any{"type": "message", "id": "msg_hub", "role": "assistant",
					"status": "in_progress", "content": []any{}}}))
		fmt.Fprintf(w, "event: response.content_part.added\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.content_part.added", "item_id": "msg_hub",
				"output_index": 0, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}))
		fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.output_text.delta", "item_id": "msg_hub",
				"output_index": 0, "content_index": 0, "delta": u.Text}))
		fmt.Fprintf(w, "event: response.output_text.done\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.output_text.done", "item_id": "msg_hub",
				"output_index": 0, "content_index": 0, "text": u.Text}))
		fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.output_item.done", "output_index": 0,
				"item": map[string]any{"type": "message", "id": "msg_hub", "role": "assistant",
					"status": "completed", "content": []any{map[string]any{
						"type": "output_text", "text": u.Text, "annotations": []any{},
					}}}}))
		// 工具调用 item：每个 tool_call 一个 function_call item（Codex 工具循环靠它）
		outItems := []any{map[string]any{
			"type": "message", "id": "msg_hub", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{
				"type": "output_text", "text": u.Text, "annotations": []any{},
			}},
		}}
		for i2, tc := range tcs {
			fn, _ := tc["function"].(map[string]any)
			id := "call_hub_" + fmt.Sprint(i2)
			if v, ok := tc["id"].(string); ok && v != "" {
				id = v
			}
			var nameVal any = fn["name"]
			ns := ""
			if flat, ok := fn["name"].(string); ok {
				if a, ok := u.ToolAlias[flat]; ok {
					nameVal, ns = a.Name, a.Namespace
				}
			}
			item := map[string]any{
				"type": "function_call", "id": id, "call_id": id,
				"name": nameVal, "arguments": fn["arguments"], "status": "completed",
			}
			if ns != "" {
				item["namespace"] = ns
			}
			// 先 output_item.added 再 done（Codex 事件序列要求）
			fmt.Fprintf(w, "event: response.output_item.added\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "response.output_item.added",
					"output_index": i2 + 1, "item": item}))
			fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\n",
				mustJSONStr(map[string]any{"type": "response.output_item.done",
					"output_index": i2 + 1, "item": item}))
			outItems = append(outItems, item)
		}
		fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n",
			mustJSONStr(map[string]any{"type": "response.completed", "response": map[string]any{
				"id": "resp_hub", "object": "response", "status": "completed", "model": displayName,
				// Codex CLI 硬性要求 total_tokens；缺了会报 missing field 并重连到失败
				"usage": map[string]any{
					"input_tokens":  u.PromptTk,
					"output_tokens": u.CompletionTk,
					"total_tokens":  u.PromptTk + u.CompletionTk,
				},
				"output": outItems,
			}}))
	}
	if fl != nil {
		fl.Flush()
	}
}

// mustJSONStr 序列化为字符串。
func mustJSONStr(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func fin2(fin map[string]any, ub []byte) string {
	b, _ := json.Marshal(fin)
	return string(b) + "\n\ndata: " + string(ub)
}

// rewriteModel 只替换请求体里的 model 字段，其余原样。
func rewriteModel(body []byte, upstreamID string) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	m["model"] = mustJSON(upstreamID)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// setStream 强制 stream=false。
func setStream(body []byte, stream bool) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	m["stream"] = mustJSON(stream)
	if stream == false {
		delete(m, "stream_options")
	}
	out, _ := json.Marshal(m)
	return out
}

// sniffTokens 从完整响应体里解析 usage（兼容 OpenAI/Anthropic/Responses 三种字段名）。
func sniffTokens(raw []byte) (int, int, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, 0, false
	}
	usage, ok := m["usage"].(map[string]any)
	if !ok {
		return 0, 0, false
	}
	pick := func(keys ...string) int {
		for _, k := range keys {
			if v, ok := usage[k].(float64); ok && v > 0 {
				return int(v)
			}
		}
		return 0
	}
	p := pick("prompt_tokens", "input_tokens")
	c := pick("completion_tokens", "output_tokens")
	return p, c, p > 0 || c > 0
}

// sniffUsage 从 SSE 尾部缓冲里解析 usage（按 data: 分块 json 解析，不依赖空格格式）。
func sniffUsage(b []byte) (int, int, bool) {
	best := [2]int{}
	found := false
	for _, seg := range bytes.Split(b, []byte("data:")) {
		seg = bytes.TrimSpace(seg)
		if len(seg) == 0 || seg[0] != '{' {
			continue
		}
		var m map[string]any
		if json.Unmarshal(seg, &m) != nil {
			continue
		}
		usage, ok := m["usage"].(map[string]any)
		if !ok {
			continue
		}
		p := pickNum(usage, "prompt_tokens", "input_tokens")
		c := pickNum(usage, "completion_tokens", "output_tokens")
		if p > 0 || c > 0 {
			best[0], best[1] = p, c
			found = true
		}
	}
	return best[0], best[1], found
}

func pickNum(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok && v > 0 {
			return int(v)
		}
	}
	return 0
}

// jsonErr 统一错误响应（OpenAI / Anthropic 两种格式兼容）。
func jsonErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": code, "code": code}})
	w.Write(b)
}

// auth 从请求头取令牌。
func (h *Handler) auth(r *http.Request) (int64, bool) {
	var tok string
	if a := r.Header.Get("Authorization"); a != "" {
		tok = strings.TrimSpace(strings.TrimPrefix(a, "Bearer "))
	}
	if tok == "" {
		tok = r.Header.Get("x-api-key")
	}
	if tok == "" {
		tok = r.Header.Get("X-Api-Key")
	}
	if tok == "" {
		tok = r.URL.Query().Get("api_key")
	}
	if tok == "" {
		return 0, false
	}
	return h.D.AgentByToken(tok)
}

var _ = url.Parse
var _ = context.Background

// sanitizeTools 对 MiniMax 国内版上游做工具清洗。
// 实测 2026-12-18：它拒收 ① "tools":[] ② parameters.properties 为空的 function
// （400 invalid params, function is empty 2013）。Codex 的 shell 工具就是空
// properties，DSH/Claude 无此问题。中转层对 miniMax 域名上游清洗，其它渠道不动。
func sanitizeTools(body []byte, baseURL string) []byte {
	if !strings.Contains(baseURL, "minimax") {
		return body
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	changed := false
	// ① 空 tools 数组直接删
	if tv, ok := m["tools"]; ok {
		if arr, ok := tv.([]any); ok && len(arr) == 0 {
			delete(m, "tools")
			if _, ok := m["tool_choice"]; ok {
				delete(m, "tool_choice")
			}
			changed = true
		}
	}
	// ② parameters.properties 为空的 function 工具剔除
	//    兼容两种形态：responses 扁平（name/parameters 在顶层）
	//    与 openai-chat 嵌套（name/parameters 在 function 子对象）。
	if tv, ok := m["tools"]; ok {
		if arr, ok := tv.([]any); ok {
			keep := make([]any, 0, len(arr))
			for _, it := range arr {
				fn, _ := it.(map[string]any)
				params := map[string]any(nil)
				if fn != nil {
					if pm, ok := fn["parameters"].(map[string]any); ok {
						params = pm // 扁平
					} else if sub, ok := fn["function"].(map[string]any); ok {
						if pm, ok := sub["parameters"].(map[string]any); ok {
							params = pm // 嵌套
						}
					}
				}
				if params != nil {
					// properties 缺失或为空都算「空 function」——MiniMax 都拒收
					props, ok := params["properties"].(map[string]any)
					if !ok || len(props) == 0 {
						changed = true
						continue // 剔除空参 function
					}
				} else if fn != nil {
					// 连 parameters 都没有的 function 同样拒收
					if _, isFn := fn["function"]; !isFn {
						if _, hasP := fn["parameters"]; !hasP {
							changed = true
							continue
						}
					}
				}
				keep = append(keep, it)
			}
			if changed {
				m["tools"] = keep
			}
		}
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// flattenToolsToNested 把 responses 扁平工具（name/parameters 在顶层）转成
// 标准 OpenAI 嵌套格式（function 子对象）。MiniMax 国内版只认嵌套格式，
// 收到扁平的报 400 invalid params, function is empty (2013)——报错误导性强，
// 实际与「空」无关（2026-12-18 bisect 实测钉死）。
func flattenToolsToNested(body []byte) []byte {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	tv, ok := m["tools"]
	if !ok {
		return body
	}
	arr, ok := tv.([]any)
	if !ok {
		return body
	}
	changed := false
	for i, it := range arr {
		t, ok := it.(map[string]any)
		if !ok || t["type"] != "function" {
			continue
		}
		if _, hasFn := t["function"]; hasFn {
			continue // 已是嵌套
		}
		sub := map[string]any{}
		for _, k := range []string{"name", "description", "parameters", "strict"} {
			if v, ok := t[k]; ok {
				sub[k] = v
				delete(t, k)
			}
		}
		t["function"] = sub
		arr[i] = t
		changed = true
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}
