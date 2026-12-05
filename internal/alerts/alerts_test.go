package alerts

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestTrackerThresholdAndEdge 验证阈值触发、边沿单次通知与回落后重新激活。
func TestTrackerThresholdAndEdge(t *testing.T) {
	tr := New(time.Hour, 3)
	var mu sync.Mutex
	var fired []Snapshot
	tr.SetNotify(func(s Snapshot) {
		mu.Lock()
		fired = append(fired, s)
		mu.Unlock()
	})

	// 前两次不激活。
	tr.Record("a")
	tr.Record("b")
	if s := tr.Snapshot(); s.Active || s.Count != 2 {
		t.Fatalf("want inactive count=2, got active=%v count=%d", s.Active, s.Count)
	}

	// 第三次达阈值 → 激活 + 一次通知。
	tr.Record("c")
	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		n := len(fired)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("notify not fired, got %d", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	s := tr.Snapshot()
	if !s.Active || s.Count != 3 || s.Latest != "c" {
		t.Fatalf("want active count=3 latest=c, got %+v", s)
	}
	if s.Message == "" {
		t.Fatal("active snapshot must carry a message")
	}

	// 已激活状态下继续记录不重复通知（边沿语义）。
	tr.Record("d")
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	n := len(fired)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("want exactly 1 notify while active, got %d", n)
	}
}

// TestTrackerWindowPrune 验证窗口外的事件被剔除（用极短窗口，避免 sleep 长）。
func TestTrackerWindowPrune(t *testing.T) {
	tr := New(40*time.Millisecond, 2)
	tr.Record("a")
	time.Sleep(80 * time.Millisecond)
	tr.Record("b")
	// a 已滑出窗口 → 只剩 1 条，未达阈值 2。
	if s := tr.Snapshot(); s.Active || s.Count != 1 {
		t.Fatalf("want inactive count=1 after prune, got active=%v count=%d", s.Active, s.Count)
	}
}

// TestTrackerDefaults 验证非法入参回落默认（window 1h / threshold 3）。
func TestTrackerDefaults(t *testing.T) {
	tr := New(0, 0)
	s := tr.Snapshot()
	if s.Threshold != 3 || s.WindowSec != 3600 {
		t.Fatalf("want default threshold=3 window=3600, got %d/%d", s.Threshold, s.WindowSec)
	}
}

// TestWebhookBodyShapes 验证载荷形状：群机器人用 msgtype/text，通用端点用快照 + text。
func TestWebhookBodyShapes(t *testing.T) {
	s := Snapshot{
		Kind:      KindSessionBurst,
		Active:    true,
		Count:     4,
		Threshold: 3,
		WindowSec: 3600,
		Latest:    "喵爷",
		Message:   "上游登录态正在批量失效（12153），请重新登录受影响账号",
	}

	raw, err := webhookBody(s, true)
	if err != nil {
		t.Fatalf("bot body: %v", err)
	}
	var bot struct {
		MsgType string `json:"msgtype"`
		Text    struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if err := json.Unmarshal(raw, &bot); err != nil {
		t.Fatalf("bot body unmarshal: %v", err)
	}
	if bot.MsgType != "text" || !strings.Contains(bot.Text.Content, "喵爷") {
		t.Fatalf("unexpected bot body: %s", raw)
	}

	raw, err = webhookBody(s, false)
	if err != nil {
		t.Fatalf("generic body: %v", err)
	}
	var gen struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
		Count int   `json:"count"`
	}
	if err := json.Unmarshal(raw, &gen); err != nil {
		t.Fatalf("generic body unmarshal: %v", err)
	}
	if gen.Kind != string(KindSessionBurst) || gen.Count != 4 || gen.Text == "" {
		t.Fatalf("unexpected generic body: %s", raw)
	}
}

// TestIsTextBotEndpoint 验证群机器人域名识别。
func TestIsTextBotEndpoint(t *testing.T) {
	cases := map[string]bool{
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x": true,
		"https://oapi.dingtalk.com/robot/send?access_token=x":    true,
		"https://hooks.slack.com/services/x":                     false,
		"https://example.com/hook":                               false,
	}
	for u, want := range cases {
		if got := isTextBotEndpoint(u); got != want {
			t.Errorf("%s: want %v, got %v", u, want, got)
		}
	}
}

// TestWebhookNotifyDisabled 验证空 URL 返回 nil（main 据此跳过 SetNotify）。
func TestWebhookNotifyDisabled(t *testing.T) {
	if fn := WebhookNotify("  "); fn != nil {
		t.Fatal("blank url must yield nil NotifyFunc")
	}
}
