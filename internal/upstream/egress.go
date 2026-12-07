// egress.go 按账号绑定出站源 IP（多 WAN 分流）。
//
// 设计：账号 UID 经稳定哈希分配到配置的出口 IP 池之一，同一账号恒定同一出口
// （避免同账号出口 IP 跳变——那比单 IP 多号更像异常）。出口 IP 通过 context
// 透传到 Transport 的 DialContext，用 net.Dialer.LocalAddr 绑定为连接源 IP；
// 宿主机策略路由把来自这些别名的流量直连爱快，爱快 stream_ipport 按源 IP 钉 WAN。
//
// 空池（默认）= 不启用分流，DialContext 不设 LocalAddr，行为与改造前完全一致。
package upstream

import (
	"context"
	"hash/fnv"
	"net"
	"net/http"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// egressIPKey 是 context 里携带出站源 IP 的私有键类型，避免与其他包冲突。
type egressIPKey struct{}

// WithEgressIP 把出站源 IP 注入 context，供 Transport.DialContext 读取绑定。
// ip 为空或非法时等同于不设置（回退系统默认出口）。
func WithEgressIP(ctx context.Context, ip string) context.Context {
	if ctx == nil {
		return ctx
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		return ctx
	}
	return context.WithValue(ctx, egressIPKey{}, ip)
}

// egressIPFrom 读取 context 里的出站源 IP，无则返回空串。
func egressIPFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	ip, _ := ctx.Value(egressIPKey{}).(string)
	return ip
}

// EgressIPFor 按 uid 从 ips 池稳定分配一个出口 IP。
//
// 用 FNV-1a（标准库、无依赖、跨进程稳定）：同一 UID 在任意重启后恒落到同一出口，
// 不同 UID 大致均匀分散。ips 为空返回空串（不绑定，走系统默认出口）。
//
// 注意：本函数是**纯哈希**，不看覆盖表。实际出站口径请用 ResolveEgressIP
// （覆盖优先），以免面板展示与网关真实分流不一致。
func EgressIPFor(uid string, ips []string) string {
	if len(ips) == 0 {
		return ""
	}
	if len(ips) == 1 {
		return ips[0]
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return ips[int(h.Sum32())%len(ips)]
}

// ResolveEgressIP 账号出口的**唯一权威口径**：覆盖表优先，缺省回落稳定哈希。
//
// 覆盖（overrides: uid → 出口 IP）用于人工均衡——纯哈希在号少时容易撞桶
// （三桶两球撞一起的概率 1/3），会把多个账号挤到同一条宽带上，放大「同 IP 多号」
// 风控。覆盖值必须是 ips 池内的地址，否则忽略该条并回落哈希（防止绑到未配置
// 策略路由的 IP 导致出站直接失败）。
func ResolveEgressIP(uid string, ips []string, overrides map[string]string) string {
	if len(ips) == 0 {
		return ""
	}
	if uid != "" && len(overrides) > 0 {
		if want, ok := overrides[uid]; ok {
			for _, ip := range ips {
				if ip == want {
					return want
				}
			}
		}
	}
	return EgressIPFor(uid, ips)
}

// BindAccountEgress 给一个已构造好的 *http.Request 注入账号出口，返回带绑定的新请求。
// 所有携带账号的上游请求（签到/任务/余额/活动上报/资料查询等）都应在 http.NewRequest
// 之后、发送之前调用本函数，确保它们与 chat/刷新令牌走同一个账号专用出口。
//
// 语义：
//   - a 为 nil、出口池为空 → 返回原 req 不变（不启用分流时零回归）。
//   - 保留 req 原有 ctx（含调用方的超时/取消），只在其上叠加出口 IP。
//   - WithEgressIP 内部会校验 IP 合法性，非法值等同不设置。
func (c *Client) BindAccountEgress(req *http.Request, a *auth.Auth) *http.Request {
	if req == nil || a == nil || len(c.EgressIPs) == 0 {
		return req
	}
	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	return req.WithContext(WithEgressIP(ctx, c.egressIPFor(a.UID)))
}
