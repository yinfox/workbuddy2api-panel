// Package alerts 运行期告警：在内存里维护滑动时间窗的事件时间线，用于
// 「上游批量吊销登录态」这类必须人工介入、且发生时要立刻知道的事件。
//
// 设计取舍：
//   - 纯内存、无持久化：告警是运维信号的放大器，不是审计日志；重启后重新累积，
//     避免把上一次的陈旧状态当成新告警。
//   - 固定窗口 + 计数阈值：12153 单发属常态（网络抖动、刷新竞态），成片出现才
//     是上游清号。阈值 3 次/小时与 pool 的连续 3 次禁用口径一致。
//   - 通知（webhook）只在「未激活 → 激活」的边沿触发一次，不做持续轰炸；
//     回落后再次激活会重新通知。
package alerts

import (
	"sync"
	"time"
)

// Kind 告警类型（当前只有一种，预留扩展）。
type Kind string

const (
	// KindSessionBurst 12153 会话/refresh token 批量失效（上游清号）。
	KindSessionBurst Kind = "session_dead_burst"
)

// Snapshot 告警快照（面板/接口透出形态）。
//
// FirstAt/LastAt 用 RFC3339 字符串而非 time.Time：encoding/json 的 omitempty
// 对 struct 无效（time.Time 永远被序列化成 "0001-01-01T00:00:00Z"），
// 空告警会在面板上显示一个假时间点，比不显示更糟。
type Snapshot struct {
	Kind      Kind   `json:"kind"`
	Active    bool   `json:"active"`
	Count     int    `json:"count"`      // 窗口内事件数
	Threshold int    `json:"threshold"`  // 触发阈值
	WindowSec int    `json:"window_sec"` // 窗口秒数
	FirstAt   string `json:"first_at,omitempty"`
	LastAt    string `json:"last_at,omitempty"`
	Latest    string `json:"latest,omitempty"` // 最近一次事件的主体（账号标签）
	Message   string `json:"message,omitempty"`
}

// NotifyFunc 激活边沿回调（webhook 等）。实现方自行处理重试/超时，
// Tracker 只保证在 goroutine 中调用且不阻塞事件记录。
type NotifyFunc func(Snapshot)

// Tracker 滑动窗口计数器。
type Tracker struct {
	mu        sync.Mutex
	window    time.Duration
	threshold int
	events    []time.Time // 升序，窗口外的前缀在每次记录时剔除
	labels    []string    // 与 events 一一对应的主体标签
	active    bool
	notify    NotifyFunc
}

// New 构造。window<=0 回落 1 小时，threshold<=0 回落 3。
func New(window time.Duration, threshold int) *Tracker {
	if window <= 0 {
		window = time.Hour
	}
	if threshold <= 0 {
		threshold = 3
	}
	return &Tracker{window: window, threshold: threshold}
}

// SetNotify 注入激活边沿回调（须在开始记录前调用；nil = 不通知）。
func (t *Tracker) SetNotify(fn NotifyFunc) {
	t.mu.Lock()
	t.notify = fn
	t.mu.Unlock()
}

// Record 记录一次事件；label 用于定位（账号昵称/uid），可为空。
func (t *Tracker) Record(label string) {
	t.mu.Lock()
	now := time.Now()
	cut := now.Add(-t.window)
	i := 0
	for i < len(t.events) && t.events[i].Before(cut) {
		i++
	}
	if i > 0 {
		t.events = append(t.events[:0], t.events[i:]...)
		t.labels = append(t.labels[:0], t.labels[i:]...)
	}
	t.events = append(t.events, now)
	t.labels = append(t.labels, label)

	fire := false
	if !t.active && len(t.events) >= t.threshold {
		t.active = true
		fire = true
	}
	var snap Snapshot
	var fn NotifyFunc
	if fire {
		snap = t.snapshotLocked()
		fn = t.notify
	}
	t.mu.Unlock()

	if fire && fn != nil {
		go fn(snap)
	}
}

// Snapshot 返回当前快照（面板轮询用；回落后 Active 自动变 false）。
func (t *Tracker) Snapshot() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

func (t *Tracker) snapshotLocked() Snapshot {
	s := Snapshot{
		Kind:      KindSessionBurst,
		Threshold: t.threshold,
		WindowSec: int(t.window / time.Second),
	}
	now := time.Now()
	cut := now.Add(-t.window)
	kept := 0
	for _, at := range t.events {
		if at.After(cut) {
			kept++
		}
	}
	s.Count = kept
	t.active = kept >= t.threshold
	s.Active = t.active
	if n := len(t.events); n > 0 {
		s.LastAt = t.events[n-1].Format(time.RFC3339)
		s.Latest = t.labels[n-1]
	}
	if kept > 0 {
		s.FirstAt = t.events[len(t.events)-kept].Format(time.RFC3339)
	}
	s.Message = message(s)
	return s
}

func message(s Snapshot) string {
	if s.Active {
		return "上游登录态正在批量失效（12153），请重新登录受影响账号"
	}
	return ""
}
