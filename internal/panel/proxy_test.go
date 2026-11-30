package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

func proxyPost(t *testing.T, p *Panel, uid, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/"+uid+"/proxy", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestAccountProxyEndpointMasksAndPersists(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	pl := pool.New(statePath)
	defer pl.Close()
	pl.Add(&auth.Auth{UID: "u1", Nickname: "n1"})
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key", Version: "test"})

	code, out := proxyPost(t, pn, "u1", `{"proxy":"socks5://user:secret@127.0.0.1:1080"}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("set proxy: code=%d body=%v", code, out)
	}
	masked, _ := out["proxy"].(string)
	if !strings.Contains(masked, "user:xxxxx@") || strings.Contains(masked, "secret") {
		t.Fatalf("response proxy not masked: %q", masked)
	}
	raw := pl.Proxy("u1")
	if raw != "socks5://user:secret@127.0.0.1:1080" {
		t.Fatalf("stored proxy = %q", raw)
	}
	if st, ok := pl.Status("u1"); !ok || strings.Contains(st.Proxy, "secret") {
		t.Fatalf("status proxy not masked: %+v", st.Proxy)
	}

	// 重启（重新读取 state.json）后代理仍在。
	pl2 := pool.New(statePath)
	defer pl2.Close()
	if got := pl2.Proxy("u1"); got != raw {
		t.Fatalf("proxy after reload = %q, want %q", got, raw)
	}

	// 留空保存 = 清空，恢复直连。
	code, out = proxyPost(t, pn, "u1", `{"proxy":""}`)
	if code != http.StatusOK || out["proxy"] != "" {
		t.Fatalf("clear proxy: code=%d body=%v", code, out)
	}
	if pl.Proxy("u1") != "" {
		t.Fatal("proxy not cleared")
	}
}

func TestAccountProxyRejectsInvalidAndUnknown(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1"})
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key"})

	for _, body := range []string{
		`{"proxy":"ftp://127.0.0.1:21"}`,
		`{"proxy":"http://"}`,
		`{"proxy":"http://host:8080/path"}`,
		`not json`,
	} {
		if code, _ := proxyPost(t, pn, "u1", body); code != http.StatusBadRequest {
			t.Errorf("body %q: code=%d, want 400", body, code)
		}
	}
	if pl.Proxy("u1") != "" {
		t.Fatal("invalid proxy must not be stored")
	}
	if code, _ := proxyPost(t, pn, "missing", `{"proxy":"http://127.0.0.1:8080"}`); code != http.StatusNotFound {
		t.Errorf("unknown account code=%d, want 404", code)
	}
}
