package panel

import (
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

func TestBuildEgressPoolsAllocationMatchesGateway(t *testing.T) {
	ips := []string{"192.168.5.81", "192.168.5.82", "192.168.5.83"}
	labels := []string{"电信 wan1", "联通 wan2", "联通 wan3"}
	public := map[string]string{
		"192.168.5.81": "121.235.118.184",
		"192.168.5.82": "122.193.180.8",
		"192.168.5.83": "116.147.111.202",
	}
	accs := []pool.Status{
		{UID: "u1", Nickname: "甲", Realm: "cn"},
		{UID: "u2", Nickname: "乙", Realm: "global", Disabled: true, DisabledReason: "12153"},
		{UID: "u3", Nickname: "丙", Realm: "cn"},
	}

	got := buildEgressPools(ips, labels, accs, public, nil)
	if len(got) != 3 {
		t.Fatalf("pools len=%d want 3", len(got))
	}

	// 每个账号必须出现在 EgressIPFor 算出的那个池，且只出现一次。
	total := 0
	for i, p := range got {
		if p.Index != i+1 {
			t.Errorf("pool[%d].Index=%d want %d", i, p.Index, i+1)
		}
		if p.Label != labels[i] {
			t.Errorf("pool[%d].Label=%q want %q", i, p.Label, labels[i])
		}
		if !p.PublicOK || p.PublicIP != public[ips[i]] {
			t.Errorf("pool[%d] public=%q ok=%v want %q", i, p.PublicIP, p.PublicOK, public[ips[i]])
		}
		for _, a := range p.Accounts {
			total++
			wantIP := upstream.EgressIPFor(a.UID, ips)
			if wantIP != ips[i] {
				t.Errorf("account %s in pool %s(%d) but gateway routes to %s", a.UID, ips[i], i, wantIP)
			}
		}
	}
	if total != len(accs) {
		t.Fatalf("accounts placed=%d want %d", total, len(accs))
	}
}

func TestBuildEgressPoolsDisabledAndReason(t *testing.T) {
	ips := []string{"192.168.5.81"}
	accs := []pool.Status{
		{UID: "u2", Nickname: "乙", Realm: "global", Disabled: true, DisabledReason: "11140"},
	}
	got := buildEgressPools(ips, nil, accs, nil, nil)
	if len(got) != 1 || len(got[0].Accounts) != 1 {
		t.Fatalf("unexpected: %+v", got)
	}
	a := got[0].Accounts[0]
	if !a.Disabled || a.Reason != "11140" || a.Realm != "global" {
		t.Errorf("account view lost fields: %+v", a)
	}
	if got[0].PublicOK || got[0].PublicIP != "" {
		t.Errorf("probe failure should degrade to empty public ip: %+v", got[0])
	}
	if got[0].Label != "" {
		t.Errorf("missing labels should stay empty, got %q", got[0].Label)
	}
}

func TestBuildEgressPoolsEmptyIPS(t *testing.T) {
	got := buildEgressPools(nil, nil, []pool.Status{{UID: "u1"}}, nil, nil)
	if len(got) != 0 {
		t.Fatalf("empty ips should produce empty pools, got %+v", got)
	}
}
