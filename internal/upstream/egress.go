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
