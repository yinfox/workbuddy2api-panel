package upstream

import (
	"context"
	"net/http"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

func TestEgressIPForEmptyPool(t *testing.T) {
	if got := EgressIPFor("uid-1", nil); got != "" {
		t.Fatalf("empty pool: got %q want empty", got)
	}
	if got := EgressIPFor("uid-1", []string{}); got != "" {
		t.Fatalf("zero-len pool: got %q want empty", got)
	}
}

func TestEgressIPForSinglePool(t *testing.T) {
	want := "192.168.5.81"
	if got := EgressIPFor("any-uid", []string{want}); got != want {
		t.Fatalf("single pool: got %q want %q", got, want)
	}
}

func TestEgressIPForStable(t *testing.T) {
	pool := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	for _, uid := range []string{"alice", "bob", "f4658b94", "", "用户甲"} {
		first := EgressIPFor(uid, pool)
		for i := 0; i < 20; i++ {
			if got := EgressIPFor(uid, pool); got != first {
				t.Fatalf("uid=%q unstable: %q vs %q", uid, got, first)
			}
		}
		found := false
		for _, ip := range pool {
			if first == ip {
				found = true
			}
		}
		if !found {
			t.Fatalf("uid=%q got %q not in pool", uid, first)
		}
	}
}

func TestEgressIPForSpread(t *testing.T) {
	pool := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	hits := make(map[string]int)
	for i := 0; i < 300; i++ {
		uid := "user-" + string(rune('a'+i%26)) + "-" + string(rune('a'+(i/26)%26))
		hits[EgressIPFor(uid, pool)]++
	}
	// 300 个 UID 分到 3 个桶，每桶应 >0（FNV 分布足够均匀，不至于全落一桶）。
	for _, ip := range pool {
		if hits[ip] == 0 {
			t.Fatalf("bucket %s got zero hits: %v", ip, hits)
		}
	}
}

func TestWithEgressIPAndRead(t *testing.T) {
	ctx := context.Background()
	if got := egressIPFrom(ctx); got != "" {
		t.Fatalf("bare ctx: got %q", got)
	}
	ctx = WithEgressIP(ctx, "192.168.5.82")
	if got := egressIPFrom(ctx); got != "192.168.5.82" {
		t.Fatalf("injected ctx: got %q", got)
	}
}

func TestWithEgressIPRejectsInvalid(t *testing.T) {
	// 非法 IP 注入应被忽略，回退为空（不绑定）。
	for _, bad := range []string{"", "not-an-ip", "999.1.1.1", "::1"} {
		ctx := WithEgressIP(context.Background(), bad)
		if got := egressIPFrom(ctx); got != "" {
			t.Fatalf("bad ip %q: got %q want empty", bad, got)
		}
	}
	// nil ctx 不 panic。
	if got := WithEgressIP(nil, "192.168.5.81"); got != nil {
		t.Fatalf("nil ctx: got %v want nil", got)
	}
}

func TestConfigureEgressDisablesKeepAlive(t *testing.T) {
	c := New()
	tr := c.HTTP.Transport.(*http.Transport)
	if tr.DisableKeepAlives {
		t.Fatal("New() should keep keepalive by default (no egress)")
	}
	c.ConfigureEgress([]string{"192.168.5.81", "192.168.5.82"})
	if !tr.DisableKeepAlives {
		t.Fatal("ConfigureEgress should disable keepalive when egress enabled")
	}
	if c.HTTP.Transport != c.ChatHTTP.Transport {
		t.Fatal("HTTP and ChatHTTP must still share transport")
	}
}

func TestConfigureEgressEmptyKeepsDefault(t *testing.T) {
	c := New()
	tr := c.HTTP.Transport.(*http.Transport)
	tr.DisableKeepAlives = false
	c.ConfigureEgress(nil)
	if tr.DisableKeepAlives {
		t.Fatal("empty egress pool should not touch keepalive")
	}
	if len(c.EgressIPs) != 0 {
		t.Fatalf("empty pool: got %v", c.EgressIPs)
	}
}

// TestBindAccountEgress 覆盖签到/任务/余额等维护请求的出口绑定：
// 绑定后 req.ctx 必须带有该账号哈希出的出口 IP，且与 EgressIPFor 口径一致。
func TestBindAccountEgress(t *testing.T) {
	pool := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	c := New()
	c.ConfigureEgress(pool)

	for _, uid := range []string{"f4658b94", "e00f4c88", "747a492d", "user-x"} {
		a := &auth.Auth{UID: uid}
		req, err := http.NewRequest(http.MethodPost, "https://example.com/v2/report", nil)
		if err != nil {
			t.Fatal(err)
		}
		got := c.BindAccountEgress(req, a)
		want := EgressIPFor(uid, pool)
		if ip := egressIPFrom(got.Context()); ip != want {
			t.Fatalf("uid=%q: bound ip=%q want %q", uid, ip, want)
		}
		// 原请求不应被修改（WithContext 返回副本）。
		if ip := egressIPFrom(req.Context()); ip != "" {
			t.Fatalf("uid=%q: original req mutated, ip=%q", uid, ip)
		}
	}
}

func TestBindAccountEgressNoRegress(t *testing.T) {
	c := New()
	// 未启用分流：nil auth / 空池都应原样返回。
	req, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if got := c.BindAccountEgress(req, &auth.Auth{UID: "x"}); got != req {
		t.Fatal("empty egress pool should return req unchanged")
	}
	if got := c.BindAccountEgress(req, nil); got != req {
		t.Fatal("nil auth should return req unchanged")
	}
	if got := c.BindAccountEgress(nil, &auth.Auth{UID: "x"}); got != nil {
		t.Fatal("nil req should stay nil")
	}

	// 启用分流后，已有 ctx（含取消/超时）必须保留。
	c.ConfigureEgress([]string{"192.168.5.81"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com", nil)
	got := c.BindAccountEgress(req2, &auth.Auth{UID: "x"})
	if egressIPFrom(got.Context()) != "192.168.5.81" {
		t.Fatal("enabled pool should bind egress ip")
	}
	cancel()
	select {
	case <-got.Context().Done():
	default:
		t.Fatal("parent ctx cancel propagation lost after bind")
	}
}

// TestResolveEgressIPOverrides 覆盖表优先于哈希，且池外值回落哈希。
func TestResolveEgressIPOverrides(t *testing.T) {
	pool := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	uid := "f4658b94-9bfd-4d7d-97c9-815cebbb656d"
	hashed := EgressIPFor(uid, pool)

	// 无覆盖 → 与纯哈希一致。
	if got := ResolveEgressIP(uid, pool, nil); got != hashed {
		t.Fatalf("no override: got %q want hashed %q", got, hashed)
	}

	// 覆盖到池内其它 IP → 生效。
	for _, ip := range pool {
		ov := map[string]string{uid: ip}
		if got := ResolveEgressIP(uid, pool, ov); got != ip {
			t.Fatalf("override %q: got %q", ip, got)
		}
	}

	// 覆盖值不在池内 → 忽略并回落哈希（防绑到未配策略路由的 IP）。
	ov := map[string]string{uid: "10.0.0.1"}
	if got := ResolveEgressIP(uid, pool, ov); got != hashed {
		t.Fatalf("out-of-pool override should fall back to hash: got %q want %q", got, hashed)
	}

	// 其它 uid 的覆盖不影响本 uid。
	ov2 := map[string]string{"other-uid": "192.168.5.83"}
	if got := ResolveEgressIP(uid, pool, ov2); got != hashed {
		t.Fatalf("unrelated override leaked: got %q want %q", got, hashed)
	}

	// 空池恒返回空串（不启用分流）。
	if got := ResolveEgressIP(uid, nil, map[string]string{uid: "192.168.5.81"}); got != "" {
		t.Fatalf("empty pool should return empty, got %q", got)
	}
}

// TestClientEgressOverride 客户端注入点口径：覆盖优先于哈希。
func TestClientEgressOverride(t *testing.T) {
	pool := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	uid := "16244e4a-5b62-40cc-88c7-a31553abd653"
	hashed := EgressIPFor(uid, pool)

	c := New()
	c.ConfigureEgress(pool)
	if got := c.egressIPFor(uid); got != hashed {
		t.Fatalf("default: got %q want %q", got, hashed)
	}

	// 找一个与哈希不同的池内 IP 做覆盖。
	target := pool[0]
	if target == hashed {
		target = pool[1]
	}
	c.EgressOverrides = map[string]string{uid: target}
	if got := c.egressIPFor(uid); got != target {
		t.Fatalf("override: got %q want %q", got, target)
	}

	// BindAccountEgress 必须按覆盖后的 IP 绑定。
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/report", nil)
	got := c.BindAccountEgress(req, &auth.Auth{UID: uid})
	if ip := egressIPFrom(got.Context()); ip != target {
		t.Fatalf("BindAccountEgress ip=%q want %q", ip, target)
	}
}
