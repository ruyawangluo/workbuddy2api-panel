package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

func panelPost(t *testing.T, p *Panel, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func createProxy(t *testing.T, pn *Panel, name, url string) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"name": name, "url": url})
	return panelPost(t, pn, "proxies", string(b))
}

func TestProxyLibraryAndAccountBinding(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	pl := pool.New(statePath)
	defer pl.Close()
	pl.Add(&auth.Auth{UID: "u1", Nickname: "n1"})
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key", Version: "test"})

	code, out := createProxy(t, pn, "hk-1", "socks5://user:secret@127.0.0.1:1080")
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("create proxy: code=%d body=%v", code, out)
	}
	pv, _ := out["proxy"].(map[string]any)
	id, _ := pv["id"].(string)
	masked, _ := pv["url"].(string)
	if id == "" || !strings.Contains(masked, "user:xxxxx@") || strings.Contains(masked, "secret") {
		t.Fatalf("created proxy not masked: %v", pv)
	}

	code, out = panelPost(t, pn, "accounts/u1/proxy", `{"proxy_id":"`+id+`"}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("bind proxy: code=%d body=%v", code, out)
	}
	if got := pl.Proxy("u1"); got != "socks5://user:secret@127.0.0.1:1080" {
		t.Fatalf("account proxy = %q", got)
	}
	st, ok := pl.Status("u1")
	if !ok || st.ProxyID != id || strings.Contains(st.Proxy, "secret") {
		t.Fatalf("status = %+v", st)
	}

	// 仍被引用时拒绝删除。
	if code, _ := panelPost(t, pn, "proxies/"+id+"/remove", `{}`); code != http.StatusConflict {
		t.Fatalf("remove in-use proxy code=%d, want 409", code)
	}

	// 重启（重新读取 state.json）后代理库与绑定仍在。
	pl2 := pool.New(statePath)
	defer pl2.Close()
	if got := pl2.Proxy("u1"); got != "socks5://user:secret@127.0.0.1:1080" {
		t.Fatalf("proxy after reload = %q", got)
	}
	if list := pl2.ProxyList(); len(list) != 1 || list[0].ID != id {
		t.Fatalf("proxy library after reload = %+v", list)
	}

	// 解绑后可删除。
	if code, out := panelPost(t, pn, "accounts/u1/proxy", `{"proxy_id":""}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("clear account proxy: code=%d body=%v", code, out)
	}
	if pl.Proxy("u1") != "" {
		t.Fatal("account proxy not cleared")
	}
	if code, _ := panelPost(t, pn, "proxies/"+id+"/remove", `{}`); code != http.StatusOK {
		t.Fatalf("remove proxy code=%d, want 200", code)
	}
	if len(pl.ProxyList()) != 0 {
		t.Fatal("proxy not removed")
	}
}

func TestProxyEndpointRejectsInvalidAndUnknown(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1"})
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key"})

	for _, body := range []string{
		`{"url":"ftp://127.0.0.1:21"}`,
		`{"url":"http://"}`,
		`{"url":"http://host:8080/path"}`,
		`{"url":""}`,
		`not json`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/panel/api/proxies", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		rec := httptest.NewRecorder()
		pn.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: code=%d, want 400", body, rec.Code)
		}
	}
	if len(pl.ProxyList()) != 0 {
		t.Fatal("invalid proxy must not be stored")
	}

	code, out := createProxy(t, pn, "p1", "http://127.0.0.1:8080")
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, out)
	}
	pv, _ := out["proxy"].(map[string]any)
	id, _ := pv["id"].(string)

	if code, _ := createProxy(t, pn, "p1", "http://127.0.0.1:8081"); code != http.StatusConflict {
		t.Errorf("duplicate name code=%d, want 409", code)
	}
	if code, _ := createProxy(t, pn, "p2", "http://127.0.0.1:8080"); code != http.StatusConflict {
		t.Errorf("duplicate url code=%d, want 409", code)
	}
	if code, _ := panelPost(t, pn, "accounts/u1/proxy", `{"proxy_id":"missing"}`); code != http.StatusBadRequest {
		t.Errorf("unknown proxy code=%d, want 400", code)
	}
	if code, _ := panelPost(t, pn, "accounts/missing/proxy", `{"proxy_id":"`+id+`"}`); code != http.StatusNotFound {
		t.Errorf("unknown account code=%d, want 404", code)
	}
	if code, _ := panelPost(t, pn, "proxies/missing/remove", `{}`); code != http.StatusNotFound {
		t.Errorf("unknown proxy remove code=%d, want 404", code)
	}
	if pl.Proxy("u1") != "" {
		t.Fatal("invalid binding must not be stored")
	}
}

func TestLoginStartRejectsUnknownProxy(t *testing.T) {
	pl := pool.New("")
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key"})
	code, out := panelPost(t, pn, "login/start", `{"proxy_id":"missing"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%v, want 400", code, out)
	}
}

func TestLoginStartUsesSelectedProxyAndFailsClosed(t *testing.T) {
	var hits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "proxy blocked", http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	pl := pool.New("")
	pn := New(Config{Pool: pl, Upstream: upstream.New(), APIKey: "test-key"})
	code, out := createProxy(t, pn, "p1", proxySrv.URL)
	if code != http.StatusOK {
		t.Fatalf("create proxy: %d %v", code, out)
	}
	pv, _ := out["proxy"].(map[string]any)
	id, _ := pv["id"].(string)

	code, out = panelPost(t, pn, "login/start", `{"proxy_id":"`+id+`"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("login start code=%d body=%v, want 502", code, out)
	}
	if hits.Load() == 0 {
		t.Fatal("login/start did not use the selected proxy")
	}
}

func TestLoginDoJSONUsesProxyClient(t *testing.T) {
	var hits int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"ok":true}}`))
	}))
	defer proxySrv.Close()

	cl, err := upstream.New().ProxyHTTPClient(proxySrv.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.CloseIdleConnections()
	data, _, err := doJSON(cl, http.MethodGet, "http://upstream.invalid/ping", "", nil, "http://origin")
	if err != nil {
		t.Fatal(err)
	}
	if hits != 1 || !strings.Contains(string(data), `"ok":true`) {
		t.Fatalf("hits=%d data=%s, want proxied request", hits, data)
	}
}

func TestLegacyAccountProxyMigratesToLibrary(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	raw := `{"accounts":{"u1":{"proxy":"socks5://user:secret@127.0.0.1:1080"}}}`
	if err := os.WriteFile(statePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	pl := pool.New(statePath)
	defer pl.Close()

	if got := pl.Proxy("u1"); got != "socks5://user:secret@127.0.0.1:1080" {
		t.Fatalf("legacy proxy = %q", got)
	}
	list := pl.ProxyList()
	if len(list) != 1 || list[0].Accounts != 1 {
		t.Fatalf("legacy migration list = %+v", list)
	}
	st, _ := pl.Status("u1")
	if st.ProxyID != list[0].ID {
		t.Fatalf("legacy account not bound: %+v", st)
	}

	// 迁移结果应回写到 state.json，供下次启动直接读取代理库。
	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"proxies"`) || !strings.Contains(string(saved), list[0].ID) {
		t.Fatalf("state not rewritten with proxy library: %s", saved)
	}
}
