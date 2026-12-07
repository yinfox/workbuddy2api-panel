package upstream

import (
	"context"
	"net/http"
	"testing"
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
