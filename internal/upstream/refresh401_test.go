// 401 按需刷新+原位重试（回搬上游 v1.15.1 yreidev dfb7deb）的行为测试：
//  1. APISIX 网关 401 HTML（非 12153）→ 单飞刷新一次、原位重发一次，成功即恢复；
//  2. 刷新接口返回 12153（refresh token revoked）→ 透出 ErrSessionDead 供禁用换号；
//  3. billing 域（余额/签到）同样自愈，且 30s 负缓存抑制并发重复刷新。
package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const apisix401HTML = `<html><head><title>401 Authorization Required</title></head>` +
	`<body><center><h1>401 Authorization Required</h1></center><hr><center>openresty</center>` +
	`<p><em>Powered by <a href="https://apisix.apache.org/">APISIX</a>.</em></p></body></html>`

func TestChatStream401RefreshAndRetry(t *testing.T) {
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh"):
			refreshCalls.Add(1)
			if r.Header.Get("X-Refresh-Token") == "rt-good" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-fresh","refreshToken":"rt-good-2","expiresIn":3600}}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":12153,"msg":"12153:refresh token failed:idsvc token: invalid_grant: refresh token revoked (http 401)"}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			if r.Header.Get("Authorization") == "Bearer at-fresh" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[]}\n\n"))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(apisix401HTML))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	a := &auth.Auth{UID: "u-good", AccessToken: "at-stale", RefreshToken: "rt-good", ExpiresAt: time.Now().Add(time.Hour).Unix()}

	rc, status, _, err := c.ChatStream(a, []byte(`{"model":"x","stream":true}`), "", ChatMeta{})
	if err != nil || status != http.StatusOK {
		t.Fatalf("401 后应刷新并重试成功: status=%d err=%v", status, err)
	}
	rc.Close()
	if got := a.AccessTokenValue(); got != "at-fresh" {
		t.Fatalf("新 accessToken 未写回: %q", got)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("应只刷新 1 次，实际 %d", refreshCalls.Load())
	}
}

func TestChatStream401RefreshRevokedIsSessionDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":12153,"msg":"12153:refresh token failed:idsvc token: invalid_grant: refresh token revoked (http 401)"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(apisix401HTML))
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	a := &auth.Auth{UID: "u-dead", AccessToken: "at-dead", RefreshToken: "rt-dead", ExpiresAt: time.Now().Add(time.Hour).Unix()}

	_, _, _, err := c.ChatStream(a, []byte(`{"model":"x"}`), "", ChatMeta{})
	ue, ok := err.(*Error)
	if !ok || ue.Kind != ErrSessionDead {
		t.Fatalf("刷新回 12153 应透出 ErrSessionDead: %#v", err)
	}
}

func TestBilling401RefreshAndNegativeCache(t *testing.T) {
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh"):
			refreshCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":12153,"msg":"12153:refresh token failed:idsvc token: invalid_grant: refresh token revoked (http 401)"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(apisix401HTML))
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	a := &auth.Auth{UID: "u-nc", AccessToken: "at-x", RefreshToken: "rt-x", ExpiresAt: time.Now().Add(time.Hour).Unix()}

	for i := 0; i < 3; i++ {
		if _, _, _, _, _, err := c.UserResourceDetailedWithExpiry(a, 0); err == nil {
			t.Fatalf("第 %d 次应返回错误", i+1)
		}
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("30s 负缓存窗口内应只刷新 1 次，实际 %d", refreshCalls.Load())
	}
}
