// egress.go 面板出口池观测：把网关的按账号分流映射可视化。
//
// 与网关共用 upstream.EgressIPFor 计算账号归属（同一算法、同一顺序），
// 面板展示的池分配即网关实际走的分流，不是另一套近似口径。
//
// 公网出口 IP 用绑定各出口源 IP 的独立 HTTP 请求探测（ip.sb），5 分钟缓存；
// 探测失败留空并降级，不影响账号分配展示，也不阻塞面板其余接口。
package panel

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// egressProbeTTL 公网出口 IP 探测缓存时长。三条宽带 PPPoE 重拨才换 IP，
// 5 分钟足够新鲜，又避免每次面板刷新都发 3 个外网请求。
const egressProbeTTL = 5 * time.Minute

// egressAccountView 出口池内的账号摘要（脱敏，仅 uid/nickname/域/禁用态）。
type egressAccountView struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Realm    string `json:"realm,omitempty"`
	Disabled bool   `json:"disabled"`
	Reason   string `json:"reason,omitempty"`
}

// egressPoolView 单个出口池的观测快照。
type egressPoolView struct {
	Index    int                 `json:"index"`
	LocalIP  string              `json:"local_ip"`
	Label    string              `json:"label,omitempty"`
	PublicIP string              `json:"public_ip,omitempty"`
	PublicOK bool                `json:"public_ok"` // true=探测成功；false=未探测/失败
	Accounts []egressAccountView `json:"accounts"`
}

// egressPublicSnapshot 公网 IP 探测结果缓存。
type egressPublicSnapshot struct {
	at  time.Time
	ips map[string]string // localIP → 公网 IP（空串=探测失败）
}

// buildEgressPools 按 ResolveEgressIP（覆盖优先 + 稳定哈希）把账号分到各池，
// 纯函数便于单测。public/localLabels 可为 nil（对应探测失败/未配置标签）。
func buildEgressPools(ips, labels []string, accs []pool.Status, public map[string]string, overrides map[string]string) []egressPoolView {
	pools := make([]egressPoolView, len(ips))
	index := make(map[string]int, len(ips))
	for i, ip := range ips {
		pools[i] = egressPoolView{
			Index:    i + 1,
			LocalIP:  ip,
			Accounts: []egressAccountView{},
		}
		if i < len(labels) {
			pools[i].Label = labels[i]
		}
		if pub := public[ip]; pub != "" {
			pools[i].PublicIP = pub
			pools[i].PublicOK = true
		}
		index[ip] = i
	}
	for _, a := range accs {
		ip := upstream.ResolveEgressIP(a.UID, ips, overrides)
		i, ok := index[ip]
		if !ok {
			continue
		}
		pools[i].Accounts = append(pools[i].Accounts, egressAccountView{
			UID:      a.UID,
			Nickname: a.Nickname,
			Realm:    a.Realm,
			Disabled: a.Disabled,
			Reason:   a.DisabledReason,
		})
	}
	return pools
}

// probeEgressPublicIP 绑定 localIP 作为源 IP 请求公网回显，返回出口公网 IP。
// 失败一律返回空串（面板降级显示「探测失败」，不影响分流本身）。
func probeEgressPublicIP(localIP string) string {
	parsed := net.ParseIP(localIP)
	if parsed == nil || parsed.To4() == nil {
		return ""
	}
	dialer := &net.Dialer{
		LocalAddr: &net.TCPAddr{IP: parsed},
		Timeout:   6 * time.Second,
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}
	cli := &http.Client{Transport: tr, Timeout: 8 * time.Second}
	resp, err := cli.Get("https://ip.sb")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	got := strings.TrimSpace(string(body))
	if net.ParseIP(got) == nil {
		return ""
	}
	return got
}

// egress 出口池观测接口。
func (p *Panel) egress(w http.ResponseWriter, r *http.Request) {
	var ips, labels []string
	var overrides map[string]string
	if p.cfg.Upstream != nil {
		ips = append([]string(nil), p.cfg.Upstream.EgressIPs...)
		labels = append([]string(nil), p.cfg.EgressLabels...)
		overrides = p.cfg.EgressOverrides
	}

	// 未启用分流：返回 enabled=false，前端隐藏卡片。
	if len(ips) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"pools":   []egressPoolView{},
		})
		return
	}

	// 公网 IP 探测（带缓存，并发，失败降级）。force=1 强制重探（面板刷新按钮）。
	if r.URL.Query().Get("force") == "1" {
		p.egressMu.Lock()
		p.egressPublic = nil
		p.egressMu.Unlock()
	}
	p.egressMu.Lock()
	snap := p.egressPublic
	if snap == nil || time.Since(snap.at) > egressProbeTTL {
		results := make([]string, len(ips))
		var wg sync.WaitGroup
		for i, ip := range ips {
			wg.Add(1)
			go func(i int, ip string) {
				defer wg.Done()
				results[i] = probeEgressPublicIP(ip)
			}(i, ip)
		}
		wg.Wait()
		pub := make(map[string]string, len(ips))
		for i, ip := range ips {
			pub[ip] = results[i]
		}
		snap = &egressPublicSnapshot{at: time.Now(), ips: pub}
		p.egressPublic = snap
	}
	public := snap.ips
	probedAt := snap.at.Format(time.RFC3339)
	p.egressMu.Unlock()

	var accs []pool.Status
	if p.cfg.Pool != nil {
		accs = p.cfg.Pool.List()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":   true,
		"probed_at": probedAt,
		"pools":     buildEgressPools(ips, labels, accs, public, overrides),
	})
}
