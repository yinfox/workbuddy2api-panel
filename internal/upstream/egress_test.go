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
