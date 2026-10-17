// responses.go 支持 OpenAI Responses API（POST /v1/responses），供 Codex CLI 等
// 只认 Responses 协议的客户端使用。
//
// 实现策略：协议转换层，不碰账号池/轮转/错误处置等核心链路——
//   - 入站：Responses 请求体 → chat completions 请求体，复用 h.chatCompletions
//     全部既有能力（选号、粘性、降级、标记修复、用量账本）。
//   - 出站非流式：recorder 捕获 chat JSON → 组装 Response 对象。
//   - 出站流式：sseTranslator 作为 ResponseWriter 拦截 chat.completion.chunk
//     帧，逐帧翻译成 response.* 事件族写回客户端。
package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 入站转换：Responses request → chat completions request
// ---------------------------------------------------------------------------

type responsesRequest struct {
	Model             string           `json:"model"`
	Instructions      string           `json:"instructions"`
	Input             json.RawMessage  `json:"input"`
	Stream            bool             `json:"stream"`
	Tools             []map[string]any `json:"tools"`
	ToolChoice        any              `json:"tool_choice"`
	ParallelToolCalls *bool            `json:"parallel_tool_calls"`
	Temperature       *float64         `json:"temperature"`
	TopP              *float64         `json:"top_p"`
	MaxOutputTokens   *int64           `json:"max_output_tokens"`
	Reasoning         *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Metadata map[string]any `json:"metadata"`
	User     string         `json:"user"`
}

// responsesInputItem Responses input 数组元素（message / function_call /
// function_call_output / reasoning 等，未知类型跳过）。
type responsesInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// toChatBody 把 Responses 请求体转换为 chat completions 请求体。
// 转换规则：
//   - instructions → 开头一条 system 消息（网关 PromptMode 的后续改写语义不变）；
//   - input 字符串 → 单条 user 消息；数组逐项映射（message / function_call /
//     function_call_output），reasoning 等未知项跳过；
//   - tools（function 型）→ chat tools；reasoning.effort → reasoning_effort；
//   - max_output_tokens → max_tokens；metadata/user/temperature/top_p 透传；
//   - stream=true 时注入 stream_options.include_usage（上游不支持则由
//     sanitize 管线剔除），保证流尾能拿到 usage 组装 response.completed。
func (r *responsesRequest) toChatBody() ([]byte, error) {
	messages := make([]map[string]any, 0, 8)
	if s := strings.TrimSpace(r.Instructions); s != "" {
		messages = append(messages, map[string]any{"role": "system", "content": s})
	}
	if len(r.Input) > 0 {
		var asString string
		if err := json.Unmarshal(r.Input, &asString); err == nil {
			messages = append(messages, map[string]any{"role": "user", "content": asString})
		} else {
			var items []responsesInputItem
			if err := json.Unmarshal(r.Input, &items); err != nil {
				return nil, fmt.Errorf("input must be a string or an array: %w", err)
			}
			for _, it := range items {
				messages = appendInputItem(messages, it)
			}
		}
	}

	chat := map[string]any{
		"model":    r.Model,
		"messages": messages,
		"stream":   r.Stream,
	}
	if r.Stream {
		chat["stream_options"] = map[string]any{"include_usage": true}
	}
	var tools []map[string]any
	for _, t := range r.Tools {
		if t["type"] != "function" {
			continue // web_search 等内置工具上游不支持，跳过
		}
		fn := map[string]any{"name": t["name"]}
		if d, ok := t["description"]; ok {
			fn["description"] = d
		}
		if p, ok := t["parameters"]; ok {
			fn["parameters"] = p
		}
		tools = append(tools, map[string]any{"type": "function", "function": fn})
	}
	if len(tools) > 0 {
		chat["tools"] = tools
	}
	switch tc := r.ToolChoice.(type) {
	case string:
		if tc != "" {
			chat["tool_choice"] = tc
		}
	case map[string]any:
		if tc["type"] == "function" {
			if name, ok := tc["name"].(string); ok {
				chat["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
			}
		}
	}
	if r.ParallelToolCalls != nil {
		chat["parallel_tool_calls"] = *r.ParallelToolCalls
	}
	if r.Temperature != nil {
		chat["temperature"] = *r.Temperature
	}
	if r.TopP != nil {
		chat["top_p"] = *r.TopP
	}
	if r.MaxOutputTokens != nil {
		chat["max_tokens"] = *r.MaxOutputTokens
	}
	if r.Reasoning != nil && r.Reasoning.Effort != "" {
		chat["reasoning_effort"] = r.Reasoning.Effort
	}
	if len(r.Metadata) > 0 {
		chat["metadata"] = r.Metadata
	}
	if r.User != "" {
		chat["user"] = r.User
	}
	return json.Marshal(chat)
}

// appendInputItem 把单条 Responses input item 追加为 chat message（无法映射的跳过）。
func appendInputItem(messages []map[string]any, it responsesInputItem) []map[string]any {
	switch it.Type {
	case "message":
		role := it.Role
		if role == "" {
			role = "user"
		}
		if role == "developer" {
			role = "system" // chat 协议无 developer 角色（网关提示词改写只认 system）
		}
		return append(messages, map[string]any{"role": role, "content": responsesContentToChat(it.Content, role)})
	case "function_call":
		// 历史里的工具调用 → assistant tool_calls（id 用 call_id，供 function_call_output 配对）。
		return append(messages, map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{{
				"id":   it.CallID,
				"type": "function",
				"function": map[string]any{
					"name":      it.Name,
					"arguments": it.Arguments,
				},
			}},
		})
	case "function_call_output":
		return append(messages, map[string]any{
			"role":         "tool",
			"tool_call_id": it.CallID,
			"content":      responsesOutputToText(it.Output),
		})
	}
	// reasoning / item_reference / 未知类型：跳过（网关无状态，previous_response_id
	// 链上的引用无法解析，客户端自带历史时不会用到）。
	return messages
}

// responsesContentToChat 把 message content（字符串或 part 数组）转成 chat content。
// assistant 角色的 output_text → 纯字符串；user/system 的 input_text/input_image
// → text / image_url part（与上游多模态形态一致）。
func responsesContentToChat(raw json.RawMessage, role string) any {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	if role == "assistant" {
		var sb strings.Builder
		for _, p := range parts {
			if t, _ := p["text"].(string); p["type"] == "output_text" {
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p["type"] {
		case "input_text", "output_text", "text":
			out = append(out, map[string]any{"type": "text", "text": p["text"]})
		case "input_image":
			url, _ := p["image_url"].(string)
			out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		}
	}
	if len(out) == 0 {
		return ""
	}
	return out
}

// responsesOutputToText function_call_output 的 output（字符串或 part 数组）→ 纯文本。
func responsesOutputToText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if t, _ := p["text"].(string); t != "" {
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	return string(raw)
}

// ---------------------------------------------------------------------------
// handler 入口
// ---------------------------------------------------------------------------

// responses POST /v1/responses：转换后复用 chatCompletions 全链路。
func (h *Handler) responses(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req responsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	if req.Model == "" {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	chatBody, err := req.toChatBody()
	if err != nil {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	// 用转换后的 body 重放 chatCompletions：r.Clone 保留 ctx（clientIP/请求追踪）。
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(chatBody))
	r2.ContentLength = int64(len(chatBody))
	r2.Header = r.Header.Clone()
	r2.Header.Set("Content-Type", "application/json")

	if req.Stream {
		h.chatCompletions(newSSETranslator(w, req.Model), r2)
		return
	}
	rec := newResponseRecorder()
	h.chatCompletions(rec, r2)
	rec.flushThrough(w, req.Model)
}

// writeResponsesError Responses 协议错误形态（顶层 type/message/code 字段）。
// 非 2xx 时 Codex 只解析 error/message，与 OpenAI 信封并存兼容。
func writeResponsesError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    code,
		},
	})
}

// ---------------------------------------------------------------------------
// 出站：非流式 recorder + chat JSON → Response 对象
// ---------------------------------------------------------------------------

// responseRecorder 捕获 chatCompletions 的非流式输出（状态码 + body），
// 之后由 flushThrough 翻译成 Response 对象或原样透传错误。
type responseRecorder struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newResponseRecorder() *responseRecorder { return &responseRecorder{header: http.Header{}} }

func (rc *responseRecorder) Header() http.Header { return rc.header }
func (rc *responseRecorder) WriteHeader(status int) {
	if rc.status == 0 {
		rc.status = status
	}
}
func (rc *responseRecorder) Write(p []byte) (int, error) { return rc.buf.Write(p) }

// flushThrough 把捕获的 chat 响应写回真实客户端：200 → 翻译为 Response 对象；
// 非 200（OpenAI 错误信封）原样透传（Codex 读 error.message，信息不丢）。
func (rc *responseRecorder) flushThrough(w http.ResponseWriter, model string) {
	status := rc.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		for k, vs := range rc.header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(rc.buf.Bytes())
		return
	}
	var chat map[string]any
	if err := json.Unmarshal(rc.buf.Bytes(), &chat); err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_parse", "parse chat response: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, chatToResponse(chat, model))
}

// chatToResponse chat completion JSON → Response 对象。
// output 顺序：reasoning（有 reasoning_content）→ message（有正文）→ function_call 逐项。
// finish_reason=length → status=incomplete + incomplete_details.reason=max_output_tokens。
func chatToResponse(chat map[string]any, model string) map[string]any {
	respID := newID("resp_")
	created := int64From(chat["created"])
	if created == 0 {
		created = time.Now().Unix()
	}
	if m, _ := chat["model"].(string); m != "" {
		model = m
	}
	output := make([]any, 0, 4)
	finish := ""
	if choices, _ := chat["choices"].([]any); len(choices) > 0 {
		if choice, _ := choices[0].(map[string]any); choice != nil {
			finish, _ = choice["finish_reason"].(string)
			msg, _ := choice["message"].(map[string]any)
			if rc, _ := msg["reasoning_content"].(string); rc != "" {
				output = append(output, reasoningItem(newID("rs_"), rc))
			}
			if content, _ := msg["content"].(string); content != "" {
				output = append(output, messageItem(newID("msg_"), content))
			}
			if tcs, _ := msg["tool_calls"].([]any); len(tcs) > 0 {
				for _, tc := range tcs {
					if item, ok := functionCallItem(newID("fc_"), tc); ok {
						output = append(output, item)
					}
				}
			}
		}
	}
	resp := map[string]any{
		"id":         respID,
		"object":     "response",
		"created_at": created,
		"status":     "completed",
		"model":      model,
		"output":     output,
	}
	if finish == "length" {
		resp["status"] = "incomplete"
		resp["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if usage := responsesUsage(chat["usage"]); usage != nil {
		resp["usage"] = usage
	}
	return resp
}

func reasoningItem(id, text string) map[string]any {
	return map[string]any{
		"id":     id,
		"type":   "reasoning",
		"status": "completed",
		"summary": []map[string]any{{
			"type": "summary_text",
			"text": text,
		}},
	}
}

func messageItem(id, text string) map[string]any {
	return map[string]any{
		"id":     id,
		"type":   "message",
		"status": "completed",
		"role":   "assistant",
		"content": []map[string]any{{
			"type":        "output_text",
			"text":        text,
			"annotations": []any{},
		}},
	}
}

// functionCallItem chat tool_call → Responses function_call item。
func functionCallItem(id string, tc any) (map[string]any, bool) {
	m, _ := tc.(map[string]any)
	if m == nil {
		return nil, false
	}
	fn, _ := m["function"].(map[string]any)
	name, _ := fn["name"].(string)
	args, _ := fn["arguments"].(string)
	callID, _ := m["id"].(string)
	return map[string]any{
		"id":        id,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   callID,
		"name":      name,
		"arguments": args,
	}, true
}

// responsesUsage chat usage → Responses usage 字段族（input/output/total +
// cached_tokens 细节）。无 usage → nil（省略字段，不编造零值）。
func responsesUsage(u any) map[string]any {
	m, _ := u.(map[string]any)
	if m == nil {
		return nil
	}
	out := map[string]any{}
	if v, ok := numFrom(m["prompt_tokens"]); ok {
		out["input_tokens"] = v
	}
	if v, ok := numFrom(m["completion_tokens"]); ok {
		out["output_tokens"] = v
	}
	if v, ok := numFrom(m["total_tokens"]); ok {
		out["total_tokens"] = v
	}
	if d, _ := m["prompt_tokens_details"].(map[string]any); d != nil {
		if v, ok := numFrom(d["cached_tokens"]); ok {
			out["input_tokens_details"] = map[string]any{"cached_tokens": v}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ---------------------------------------------------------------------------
// 出站：流式 SSE 翻译器（chat.completion.chunk → response.* 事件族）
// ---------------------------------------------------------------------------

// sseTranslator 实现 http.ResponseWriter，拦截 chatCompletions 写出的 SSE 帧，
// 翻译成 Responses 事件流。仅 200 开流时翻译；非 200（错误 JSON）原样透传。
type sseTranslator struct {
	underlying  http.ResponseWriter
	status      int
	passthrough bool

	// SSE 解析缓冲（帧以 \n\n 分隔，Write 边界可能切帧）。
	buf []byte

	// 响应骨架与序号。
	respID  string
	model   string
	created int64
	seq     int
	started bool

	// 开放的输出项状态（output_index 从 0 递增）。
	outputIndex   int
	reasoningID   string // 非空 = reasoning 项开放中
	reasoningIdx  int
	reasoningTxt  strings.Builder
	textID        string // 非空 = message 项开放中
	textContent   strings.Builder
	textIndex     int                    // message 项的 output_index
	toolItems     map[int]*toolItemState // chat tool_calls[].index → 状态
	doneItems     []any                  // 已收尾的 output 项（按完成顺序，装进 response.completed）
	usage         map[string]any         // 末帧 usage（include_usage）
	finished      bool                   // response.completed/failed 已发出（幂等闸）
}

type toolItemState struct {
	itemID string
	callID string
	name   string
	args   strings.Builder
	index  int // output_index
}

func newSSETranslator(w http.ResponseWriter, model string) *sseTranslator {
	return &sseTranslator{
		underlying: w,
		respID:     newID("resp_"),
		model:      model,
		created:    time.Now().Unix(),
		toolItems:  map[int]*toolItemState{},
	}
}

func (t *sseTranslator) Header() http.Header { return t.underlying.Header() }

func (t *sseTranslator) WriteHeader(status int) {
	t.status = status
	t.passthrough = status != http.StatusOK
	t.underlying.WriteHeader(status)
}

func (t *sseTranslator) Write(p []byte) (int, error) {
	if t.passthrough {
		return t.underlying.Write(p) // 错误 JSON 原样透传
	}
	t.buf = append(t.buf, p...)
	// 逐帧解析（SSE 帧边界 \n\n）。
	for {
		idx := bytes.Index(t.buf, []byte("\n\n"))
		if idx < 0 {
			break
		}
		frame := t.buf[:idx]
		t.buf = t.buf[idx+2:]
		t.handleFrame(frame)
	}
	if f, ok := t.underlying.(http.Flusher); ok {
		f.Flush()
	}
	return len(p), nil
}

// handleFrame 处理一帧 SSE：提取 data 负载（忽略 event: 行与注释），
// [DONE] → 收尾；JSON → 翻译 chunk；解析失败的帧原样转发（如上游透传的非 JSON）。
func (t *sseTranslator) handleFrame(frame []byte) {
	var payload []byte
	for _, line := range bytes.Split(frame, []byte("\n")) {
		if b, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload = append(payload, bytes.TrimSpace(b)...)
		}
	}
	if len(payload) == 0 {
		return
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		t.finish()
		return
	}
	var chunk map[string]any
	if err := json.Unmarshal(payload, &chunk); err != nil {
		// 非 JSON 帧（如 StreamHint 注入的文本兜底）：原样转发，不丢信息。
		t.writeRaw(frame)
		return
	}
	// 上游 error 帧（StreamHint 注入的 {"error": ...}）：转 response.failed + error 事件。
	if errObj, ok := chunk["error"].(map[string]any); ok {
		msg, _ := errObj["message"].(string)
		code, _ := errObj["code"].(string)
		t.emit("error", map[string]any{"type": "error", "code": code, "message": msg})
		t.finishWithStatus("failed", map[string]any{"code": code, "message": msg})
		return
	}
	t.translateChunk(chunk)
}

// translateChunk 把一个 chat.completion.chunk 翻译成 response.* 事件序列。
func (t *sseTranslator) translateChunk(chunk map[string]any) {
	if !t.started {
		t.started = true
		if m, _ := chunk["model"].(string); m != "" {
			t.model = m
		}
		t.emit("response.created", map[string]any{"type": "response.created", "response": t.responseShell("in_progress", nil)})
		t.emit("response.in_progress", map[string]any{"type": "response.in_progress", "response": t.responseShell("in_progress", nil)})
	}
	if usage := responsesUsage(chunk["usage"]); usage != nil {
		t.usage = usage
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return // 纯 usage 帧
	}
	choice, _ := choices[0].(map[string]any)
	delta, _ := choice["delta"].(map[string]any)

	// reasoning_content → reasoning 项的 summary delta。
	if rc, _ := delta["reasoning_content"].(string); rc != "" {
		if t.reasoningID == "" {
			t.reasoningID = newID("rs_")
			t.reasoningIdx = t.openItem(map[string]any{
				"id": t.reasoningID, "type": "reasoning", "status": "in_progress", "summary": []any{},
			})
		}
		t.reasoningTxt.WriteString(rc)
		t.emit("response.reasoning_summary_text.delta", map[string]any{
			"type":          "response.reasoning_summary_text.delta",
			"item_id":       t.reasoningID,
			"output_index":  t.reasoningIdx,
			"summary_index": 0,
			"delta":         rc,
		})
	}
	// content → message 项的 output_text delta（开项前先收敛 reasoning——思考必然在正文前）。
	if c, _ := delta["content"].(string); c != "" {
		t.closeReasoning()
		if t.textID == "" {
			t.textID = newID("msg_")
			t.textIndex = t.openItem(map[string]any{
				"id": t.textID, "type": "message", "status": "in_progress",
				"role": "assistant", "content": []any{},
			})
			t.emit("response.content_part.added", map[string]any{
				"type":          "response.content_part.added",
				"item_id":       t.textID,
				"output_index":  t.textIndex,
				"content_index": 0,
				"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
			})
		}
		t.textContent.WriteString(c)
		t.emit("response.output_text.delta", map[string]any{
			"type":          "response.output_text.delta",
			"item_id":       t.textID,
			"output_index":  t.textIndex,
			"content_index": 0,
			"delta":         c,
		})
	}
	// tool_calls → function_call 项 + arguments delta。
	if tcs, _ := delta["tool_calls"].([]any); len(tcs) > 0 {
		t.closeReasoning()
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			idx := intFromAny(tc["index"])
			st := t.toolItems[idx]
			fn, _ := tc["function"].(map[string]any)
			if st == nil {
				callID, _ := tc["id"].(string)
				name, _ := fn["name"].(string)
				st = &toolItemState{itemID: newID("fc_"), callID: callID, name: name}
				st.index = t.openItem(map[string]any{
					"id": st.itemID, "type": "function_call", "status": "in_progress",
					"call_id": st.callID, "name": st.name, "arguments": "",
				})
				t.toolItems[idx] = st
			} else {
				// 首帧后补齐（上游偶发把 name 拆到后续帧）。
				if st.callID == "" {
					st.callID, _ = tc["id"].(string)
				}
				if st.name == "" {
					st.name, _ = fn["name"].(string)
				}
			}
			if args, _ := fn["arguments"].(string); args != "" {
				st.args.WriteString(args)
				t.emit("response.function_call_arguments.delta", map[string]any{
					"type":         "response.function_call_arguments.delta",
					"item_id":      st.itemID,
					"output_index": st.index,
					"delta":        args,
				})
			}
		}
	}
	// finish_reason：收尾（[DONE] 前上游通常只发一帧带 finish_reason 的 chunk）。
	if fr, _ := choice["finish_reason"].(string); fr != "" {
		t.finish()
	}
}

// openItem 发 output_item.added 并推进 output_index，返回该项的 index。
func (t *sseTranslator) openItem(item map[string]any) int {
	idx := t.outputIndex
	t.outputIndex++
	t.emit("response.output_item.added", map[string]any{
		"type":         "response.output_item.added",
		"output_index": idx,
		"item":         item,
	})
	return idx
}

// closeReasoning 思考项收尾（正文/工具调用开始前，或 finish 时）。
func (t *sseTranslator) closeReasoning() {
	if t.reasoningID == "" {
		return
	}
	id, idx, text := t.reasoningID, t.reasoningIdx, t.reasoningTxt.String()
	t.reasoningID = ""
	t.reasoningTxt.Reset()
	t.emit("response.reasoning_summary_text.done", map[string]any{
		"type":          "response.reasoning_summary_text.done",
		"item_id":       id,
		"output_index":  idx,
		"summary_index": 0,
		"text":          text,
	})
	item := reasoningItem(id, text)
	t.emit("response.output_item.done", map[string]any{
		"type":         "response.output_item.done",
		"output_index": idx,
		"item":         item,
	})
	t.doneItems = append(t.doneItems, item)
}

// finish 流尾收尾：关闭所有开放项，发 response.completed。幂等（finish_reason 帧
// 与 [DONE] 都可能触发）。
func (t *sseTranslator) finish() {
	t.finishWithStatus("completed", nil)
}

func (t *sseTranslator) finishWithStatus(status string, errObj map[string]any) {
	if t.finished {
		return // 幂等闸：finish_reason 帧与 [DONE] 都可能触发，只收尾一次
	}
	t.finished = true
	if !t.started {
		if status == "completed" {
			return // 上游空流已由 StreamHint 写 error 帧兜底，这里不重复造 completed
		}
		t.started = true
		t.emit("response.created", map[string]any{"type": "response.created", "response": t.responseShell("in_progress", nil)})
	}

	t.closeReasoning()
	// message 项收尾。
	if t.textID != "" {
		text := t.textContent.String()
		t.emit("response.output_text.done", map[string]any{
			"type":          "response.output_text.done",
			"item_id":       t.textID,
			"output_index":  t.textIndex,
			"content_index": 0,
			"text":          text,
		})
		t.emit("response.content_part.done", map[string]any{
			"type":          "response.content_part.done",
			"item_id":       t.textID,
			"output_index":  t.textIndex,
			"content_index": 0,
			"part":          map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
		})
		t.emit("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": t.textIndex,
			"item":         messageItem(t.textID, text),
		})
		t.doneItems = append(t.doneItems, messageItem(t.textID, text))
		t.textID = ""
	}
	// function_call 项收尾（按 output_index 顺序）。
	for i := 0; i < t.outputIndex; i++ {
		for idx, st := range t.toolItems {
			if st.index != i {
				continue
			}
			t.emit("response.function_call_arguments.done", map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      st.itemID,
				"output_index": st.index,
				"arguments":    st.args.String(),
			})
			item := map[string]any{
				"id": st.itemID, "type": "function_call", "status": "completed",
				"call_id": st.callID, "name": st.name, "arguments": st.args.String(),
			}
			t.emit("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": st.index,
				"item":         item,
			})
			t.doneItems = append(t.doneItems, item)
			delete(t.toolItems, idx)
		}
	}

	eventType := "response.completed"
	if status != "completed" {
		eventType = "response.failed"
	}
	t.emit(eventType, map[string]any{"type": eventType, "response": t.responseShell(status, errObj)})
}

// responseShell 组装 Response 骨架（created/in_progress/completed/failed 共用）。
// completed/failed 时带上已收尾的 output 项——部分客户端以终帧为最终状态，
// 不只看 item.done 事件流。
func (t *sseTranslator) responseShell(status string, errObj map[string]any) map[string]any {
	output := []any{}
	if status == "completed" || status == "failed" {
		output = t.doneItems
		if output == nil {
			output = []any{}
		}
	}
	resp := map[string]any{
		"id":         t.respID,
		"object":     "response",
		"created_at": t.created,
		"status":     status,
		"model":      t.model,
		"output":     output,
	}
	if t.usage != nil {
		resp["usage"] = t.usage
	}
	if errObj != nil {
		resp["error"] = errObj
	}
	return resp
}

// emit 写一条 SSE 事件（event: + data: 双行，带规范要求的 sequence_number），并立即 flush。
func (t *sseTranslator) emit(event string, data map[string]any) {
	t.seq++
	data["sequence_number"] = t.seq
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	fmt.Fprintf(t.underlying, "event: %s\ndata: %s\n\n", event, raw)
	if f, ok := t.underlying.(http.Flusher); ok {
		f.Flush()
	}
}

// writeRaw 原样转发一帧（解析失败的兜底，不丢上游信息）。
func (t *sseTranslator) writeRaw(frame []byte) {
	t.underlying.Write(append(frame, '\n', '\n'))
	if f, ok := t.underlying.(http.Flusher); ok {
		f.Flush()
	}
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

func newID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func int64From(v any) int64 {
	if n, ok := numFrom(v); ok {
		return n
	}
	return 0
}

func numFrom(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func intFromAny(v any) int {
	if n, ok := numFrom(v); ok {
		return int(n)
	}
	return 0
}
