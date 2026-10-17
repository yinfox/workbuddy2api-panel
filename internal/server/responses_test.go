package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestResponsesToChatBody_Basic 字符串 input + instructions → system + user 消息。
func TestResponsesToChatBody_Basic(t *testing.T) {
	req := &responsesRequest{Model: "cn:kimi-k2", Instructions: "be terse", Stream: true}
	req.Input = json.RawMessage(`"hello"`)
	body, err := req.toChatBody()
	if err != nil {
		t.Fatal(err)
	}
	var chat map[string]any
	if err := json.Unmarshal(body, &chat); err != nil {
		t.Fatal(err)
	}
	msgs, _ := chat["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("want 2 messages, got %d", len(msgs))
	}
	m0, _ := msgs[0].(map[string]any)
	if m0["role"] != "system" || m0["content"] != "be terse" {
		t.Fatalf("bad system msg: %v", m0)
	}
	m1, _ := msgs[1].(map[string]any)
	if m1["role"] != "user" || m1["content"] != "hello" {
		t.Fatalf("bad user msg: %v", m1)
	}
	if chat["stream"] != true {
		t.Fatal("stream not propagated")
	}
	so, _ := chat["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatal("include_usage not injected for stream")
	}
}

// TestResponsesToChatBody_Items 数组 input：message / function_call / function_call_output 映射。
func TestResponsesToChatBody_Items(t *testing.T) {
	input := `[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
		{"type":"function_call","call_id":"call_1","name":"get_time","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"10:00"},
		{"type":"reasoning","summary":[]}
	]`
	req := &responsesRequest{Model: "m"}
	req.Input = json.RawMessage(input)
	body, err := req.toChatBody()
	if err != nil {
		t.Fatal(err)
	}
	var chat map[string]any
	_ = json.Unmarshal(body, &chat)
	msgs, _ := chat["messages"].([]any)
	if len(msgs) != 3 { // reasoning 跳过
		t.Fatalf("want 3 messages, got %d: %v", len(msgs), msgs)
	}
	m0, _ := msgs[0].(map[string]any)
	parts, _ := m0["content"].([]any)
	if len(parts) != 1 {
		t.Fatalf("user content parts: %v", m0["content"])
	}
	m1, _ := msgs[1].(map[string]any)
	tcs, _ := m1["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls missing: %v", m1)
	}
	tc, _ := tcs[0].(map[string]any)
	if tc["id"] != "call_1" {
		t.Fatalf("call_id not mapped: %v", tc)
	}
	m2, _ := msgs[2].(map[string]any)
	if m2["role"] != "tool" || m2["tool_call_id"] != "call_1" || m2["content"] != "10:00" {
		t.Fatalf("bad tool output msg: %v", m2)
	}
}

// TestResponsesToChatBody_ToolsAndEffort function tools + reasoning.effort 映射。
func TestResponsesToChatBody_ToolsAndEffort(t *testing.T) {
	raw := `{
		"model":"m","input":"x","max_output_tokens":512,
		"reasoning":{"effort":"high"},
		"tools":[{"type":"function","name":"f","description":"d","parameters":{"type":"object"}},
		         {"type":"web_search"}],
		"tool_choice":{"type":"function","name":"f"}
	}`
	var req responsesRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	body, err := req.toChatBody()
	if err != nil {
		t.Fatal(err)
	}
	var chat map[string]any
	_ = json.Unmarshal(body, &chat)
	if chat["reasoning_effort"] != "high" {
		t.Fatalf("effort not mapped: %v", chat)
	}
	if chat["max_tokens"].(float64) != 512 {
		t.Fatalf("max_output_tokens not mapped: %v", chat["max_tokens"])
	}
	tools, _ := chat["tools"].([]any)
	if len(tools) != 1 { // web_search 跳过
		t.Fatalf("want 1 tool, got %v", tools)
	}
	tool, _ := tools[0].(map[string]any)
	fn, _ := tool["function"].(map[string]any)
	if fn["name"] != "f" {
		t.Fatalf("bad tool: %v", tool)
	}
	tc, _ := chat["tool_choice"].(map[string]any)
	if tc["type"] != "function" {
		t.Fatalf("bad tool_choice: %v", tc)
	}
}

// TestChatToResponse 非流式 chat JSON → Response 对象。
func TestChatToResponse(t *testing.T) {
	chat := map[string]any{
		"id": "chatcmpl-1", "created": float64(1750000000), "model": "kimi-k2",
		"choices": []any{map[string]any{
			"finish_reason": "stop",
			"message": map[string]any{
				"role":              "assistant",
				"content":           "done",
				"reasoning_content": "thinking...",
				"tool_calls": []any{map[string]any{
					"id": "call_9", "type": "function",
					"function": map[string]any{"name": "g", "arguments": "{\"a\":1}"},
				}},
			},
		}},
		"usage": map[string]any{
			"prompt_tokens": float64(10), "completion_tokens": float64(5), "total_tokens": float64(15),
			"prompt_tokens_details": map[string]any{"cached_tokens": float64(4)},
		},
	}
	resp := chatToResponse(chat, "fallback")
	if resp["model"] != "kimi-k2" {
		t.Fatalf("model: %v", resp["model"])
	}
	if resp["status"] != "completed" {
		t.Fatalf("status: %v", resp["status"])
	}
	out, _ := resp["output"].([]any)
	if len(out) != 3 {
		t.Fatalf("want reasoning+message+function_call, got %d", len(out))
	}
	types := []string{}
	for _, o := range out {
		types = append(types, o.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "reasoning,message,function_call" {
		t.Fatalf("output order: %v", types)
	}
	usage, _ := resp["usage"].(map[string]any)
	if usage["input_tokens"] != int64(10) || usage["output_tokens"] != int64(5) {
		t.Fatalf("usage: %v", usage)
	}
	det, _ := usage["input_tokens_details"].(map[string]any)
	if det["cached_tokens"] != int64(4) {
		t.Fatalf("cached_tokens: %v", det)
	}
}

// TestChatToResponse_Length finish_reason=length → incomplete。
func TestChatToResponse_Length(t *testing.T) {
	chat := map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "length",
			"message":       map[string]any{"content": "partial"},
		}},
	}
	resp := chatToResponse(chat, "m")
	if resp["status"] != "incomplete" {
		t.Fatalf("status: %v", resp["status"])
	}
	det, _ := resp["incomplete_details"].(map[string]any)
	if det["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete_details: %v", det)
	}
}

// TestSSETranslator_TextStream 流式：文本 chunk → 完整 response.* 事件序列。
func TestSSETranslator_TextStream(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := newSSETranslator(rec, "m")
	tr.WriteHeader(200)
	frames := []string{
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
	}
	for _, f := range frames {
		tr.Write([]byte("data: " + f + "\n\n"))
	}
	tr.Write([]byte("data: [DONE]\n\n"))
	out := rec.Body.String()

	for _, ev := range []string{
		"response.created", "response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.content_part.added",
		"response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.output_item.done",
		"response.completed",
	} {
		if !strings.Contains(out, "event: "+ev) {
			t.Fatalf("missing event %s in:\n%s", ev, out)
		}
	}
	if !strings.Contains(out, `"delta":"Hello"`) || !strings.Contains(out, `"delta":" world"`) {
		t.Fatalf("text deltas missing:\n%s", out)
	}
	if !strings.Contains(out, `"text":"Hello world"`) {
		t.Fatalf("final text missing:\n%s", out)
	}
	// completed 里带 usage。
	i := strings.Index(out, "response.completed")
	if !strings.Contains(out[i:], `"input_tokens":3`) {
		t.Fatalf("usage missing in completed:\n%s", out[i:])
	}
	// completed 里带完整 output 项（reasoning + message，供以终帧为准的客户端）。
	if !strings.Contains(out[i:], `"type":"reasoning"`) || !strings.Contains(out[i:], `"type":"message"`) {
		t.Fatalf("completed output items missing:\n%s", out[i:])
	}
	if !strings.Contains(out[i:], `"text":"Hello world"`) {
		t.Fatalf("completed output text missing:\n%s", out[i:])
	}
	// 事件带规范要求的 sequence_number。
	if !strings.Contains(out, `"sequence_number":1`) {
		t.Fatalf("sequence_number missing:\n%s", out)
	}
}

// TestSSETranslator_ToolCalls 流式：tool_calls chunk → function_call 事件族。
func TestSSETranslator_ToolCalls(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := newSSETranslator(rec, "m")
	tr.WriteHeader(200)
	frames := []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	for _, f := range frames {
		tr.Write([]byte("data: " + f + "\n\n"))
	}
	tr.Write([]byte("data: [DONE]\n\n"))
	out := rec.Body.String()
	if !strings.Contains(out, `"type":"function_call"`) {
		t.Fatalf("function_call item missing:\n%s", out)
	}
	if !strings.Contains(out, "response.function_call_arguments.delta") ||
		!strings.Contains(out, "response.function_call_arguments.done") {
		t.Fatalf("arguments events missing:\n%s", out)
	}
	if !strings.Contains(out, `"arguments":"{\"a\":1}"`) {
		t.Fatalf("assembled arguments missing:\n%s", out)
	}
	// 幂等：finish_reason 帧已收尾，[DONE] 不得重复 completed。
	if strings.Count(out, "event: response.completed") != 1 {
		t.Fatalf("completed emitted more than once:\n%s", out)
	}
}

// TestSSETranslator_ErrorFrame 上游 error 帧 → error + response.failed。
func TestSSETranslator_ErrorFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := newSSETranslator(rec, "m")
	tr.WriteHeader(200)
	tr.Write([]byte(`data: {"error":{"code":"6004","message":"rate limited"}}` + "\n\n"))
	out := rec.Body.String()
	if !strings.Contains(out, "event: error") || !strings.Contains(out, "event: response.failed") {
		t.Fatalf("error events missing:\n%s", out)
	}
	if !strings.Contains(out, "rate limited") {
		t.Fatalf("error message not propagated:\n%s", out)
	}
}

// TestSSETranslator_Passthrough 非 200 状态原样透传（错误 JSON 不做 SSE 翻译）。
func TestSSETranslator_Passthrough(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := newSSETranslator(rec, "m")
	tr.WriteHeader(503)
	tr.Write([]byte(`{"error":{"message":"no_healthy_account"}}`))
	if rec.Body.String() != `{"error":{"message":"no_healthy_account"}}` {
		t.Fatalf("passthrough broken: %s", rec.Body.String())
	}
}

// TestSSETranslator_SplitFrame SSE 帧被 Write 边界切开时能正确重组。
func TestSSETranslator_SplitFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := newSSETranslator(rec, "m")
	tr.WriteHeader(200)
	full := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ab\"},\"finish_reason\":\"stop\"}]}\n\n"
	tr.Write([]byte(full[:20]))
	tr.Write([]byte(full[20:]))
	out := rec.Body.String()
	if !strings.Contains(out, `"delta":"ab"`) {
		t.Fatalf("split frame lost:\n%s", out)
	}
}
