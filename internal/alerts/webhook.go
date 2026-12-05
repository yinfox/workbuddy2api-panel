package alerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// webhookTimeout 单次推送上限。告警是「尽力而为」的通知，不能因对端慢拖住
// 调度器/请求路径（Record 已在独立 goroutine 中调用本回调，这里再加超时兜底）。
const webhookTimeout = 10 * time.Second

// WebhookNotify 构造把激活边沿推送到 webhook 的 NotifyFunc；rawURL 为空时返回 nil
// （main 直接跳过 SetNotify，等价于不通知）。
//
// 载荷按目标域名自适应（运维最可能接的是企微/钉钉群机器人，两者都用
// {"msgtype":"text","text":{"content":"..."}}）：
//   - qyapi.weixin.qq.com（企业微信）/ oapi.dingtalk.com（钉钉）→ 该文本格式；
//   - 其余（自建中转、Slack incoming、ntfy 等）→ 告警快照 JSON 加一个 text 字段，
//     便于用通用脚本/人工阅读。
//
// 失败只记日志、不重试：告警重复推送比漏一条更烦人，且下一次激活边沿会再来。
func WebhookNotify(rawURL string) NotifyFunc {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	if _, err := url.Parse(rawURL); err != nil {
		log.Printf("WARN: [alerts] webhook url 非法，通知已禁用: %v", err)
		return nil
	}
	botStyle := isTextBotEndpoint(rawURL)
	httpClient := &http.Client{Timeout: webhookTimeout}

	return func(s Snapshot) {
		body, err := webhookBody(s, botStyle)
		if err != nil {
			log.Printf("WARN: [alerts] webhook 载荷构造失败: %v", err)
			return
		}
		resp, err := httpClient.Post(rawURL, "application/json", bytes.NewReader(body))
		if err != nil {
			log.Printf("WARN: [alerts] webhook 推送失败: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			log.Printf("WARN: [alerts] webhook 返回 %d（通知未确认送达）", resp.StatusCode)
			return
		}
		log.Printf("[alerts] webhook 已推送：%s", s.Message)
	}
}

// isTextBotEndpoint 判断目标是否为「群机器人文本消息」形态的端点。
func isTextBotEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "qyapi.weixin.qq.com", "oapi.dingtalk.com":
		return true
	}
	return false
}

// webhookBody 构造推送体。botStyle=true 走群机器人文本消息格式；
// 否则输出告警快照 JSON 并附一个 text 字段（通用 webhook 可直接取用）。
func webhookBody(s Snapshot, botStyle bool) ([]byte, error) {
	text := s.Message
	if text == "" {
		text = fmt.Sprintf("workbuddy2api 告警：%s", s.Kind)
	}
	var detail strings.Builder
	detail.WriteString(text)
	if s.Count > 0 {
		fmt.Fprintf(&detail, "\n窗口内 %d 次 / 阈值 %d 次 / %.0f 分钟窗口", s.Count, s.Threshold, float64(s.WindowSec)/60)
	}
	if s.Latest != "" {
		fmt.Fprintf(&detail, "\n最近受影响账号：%s", s.Latest)
	}
	if s.LastAt != "" {
		fmt.Fprintf(&detail, "\n时间：%s", s.LastAt)
	}

	if botStyle {
		return json.Marshal(struct {
			MsgType string `json:"msgtype"`
			Text    struct {
				Content string `json:"content"`
			} `json:"text"`
		}{
			MsgType: "text",
			Text:    struct {
				Content string `json:"content"`
			}{Content: detail.String()},
		})
	}

	// 通用 webhook：快照本体 + text 正文（Slack/ntfy/自建脚本都能直接读一项）。
	type generic struct {
		Snapshot
		Text string `json:"text"`
	}
	return json.Marshal(generic{Snapshot: s, Text: detail.String()})
}
