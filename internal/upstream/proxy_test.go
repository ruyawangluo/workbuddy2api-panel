package upstream

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

func TestNormalizeProxy(t *testing.T) {
	ok := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"HTTP://user:pass@proxy.example:3128/", "http://user:pass@proxy.example:3128"},
		{"socks5://u:p@127.0.0.1", "socks5://u:p@127.0.0.1:1080"},
		{"socks5h://127.0.0.1:1081", "socks5h://127.0.0.1:1081"},
		{"https://proxy.example:8443", "https://proxy.example:8443"},
	}
	for _, c := range ok {
		got, err := NormalizeProxy(c.in)
		if err != nil || got != c.want {
			t.Errorf("NormalizeProxy(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	bad := []string{
		"ftp://127.0.0.1:21",
		"http://",
		"http://host:8080/path",
		"http://host:8080?x=1",
		"http://user:pass@host:8080/#frag",
		"http://host:8080\r\nX: y",
	}
	for _, in := range bad {
		if got, err := NormalizeProxy(in); err == nil {
			t.Errorf("NormalizeProxy(%q) = %q, want error", in, got)
		}
	}
}

func TestProxyRoutesPerAccountAndChat(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		_, _ = io.WriteString(w, "a")
	}))
	defer proxyA.Close()
	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		_, _ = io.WriteString(w, "b")
	}))
	defer proxyB.Close()

	c := New()
	proxies := map[string]string{
		"a": proxyA.URL,
		"b": proxyB.URL,
	}
	c.ProxyFor = func(uid string) string { return proxies[uid] }

	bodyOf := func(cl *http.Client, a *auth.Auth) string {
		req, err := http.NewRequest(http.MethodGet, "http://upstream.invalid/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if got := bodyOf(c.clientFor(&auth.Auth{UID: "a"}), &auth.Auth{UID: "a"}); got != "a" {
		t.Fatalf("account a body = %q, want via proxy A", got)
	}
	if got := bodyOf(c.clientFor(&auth.Auth{UID: "b"}), &auth.Auth{UID: "b"}); got != "b" {
		t.Fatalf("account b body = %q, want via proxy B", got)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("proxy hits = %d/%d, want 1/1", hitsA.Load(), hitsB.Load())
	}
	if c.clientFor(&auth.Auth{UID: "none"}) != c.HTTP {
		t.Fatal("account without proxy must use the shared client")
	}

	chat := c.chatClientFor(&auth.Auth{UID: "a"})
	if chat.Transport == c.ChatHTTP.Transport {
		t.Fatal("chat client with proxy must not reuse the direct transport")
	}
	if chat.Timeout != 0 {
		t.Fatalf("chat proxy client timeout = %v, want 0 (SSE)", chat.Timeout)
	}
	if got := bodyOf(chat, &auth.Auth{UID: "a"}); got != "a" {
		t.Fatalf("chat proxy body = %q, want via proxy A", got)
	}
	if hitsA.Load() != 2 {
		t.Fatalf("proxy A hits = %d, want 2 (normal + chat)", hitsA.Load())
	}
}

func TestProxyHTTPClientUsesProxy(t *testing.T) {
	var hits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxySrv.Close()

	c := New()
	cl, err := c.ProxyHTTPClient(proxySrv.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, "http://upstream.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "via-proxy" || hits.Load() != 1 {
		t.Fatalf("body=%q hits=%d, want via proxy", body, hits.Load())
	}
	if _, err := c.ProxyHTTPClient("ftp://127.0.0.1:21", time.Second); err == nil {
		t.Fatal("invalid proxy must return an error")
	}
}

func TestInvalidProxyNeverFallsBackToDirect(t *testing.T) {
	var direct atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
	}))
	defer target.Close()

	c := New()
	c.ProxyFor = func(string) string { return "ftp://127.0.0.1:21" }
	req, err := http.NewRequest(http.MethodGet, target.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.clientFor(&auth.Auth{UID: "u"}).Do(req); err == nil {
		t.Fatal("invalid proxy must fail the request, not fall back to direct")
	}
	if direct.Load() != 0 {
		t.Fatal("invalid proxy leaked a direct request")
	}
}

// TestSOCKS5ProxyWithAuth 用最小 SOCKS5 服务端验证协议、认证与目标地址透传。
func TestSOCKS5ProxyWithAuth(t *testing.T) {
	srv := newSOCKS5TestServer(t, "user", "pass")
	c := New()
	c.ProxyFor = func(string) string { return "socks5://user:pass@" + srv.addr }
	req, err := http.NewRequest(http.MethodGet, "http://target.example:8080/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.clientFor(&auth.Auth{UID: "u"}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if got := <-srv.targets; got != "target.example:8080" {
		t.Fatalf("socks target = %q, want target.example:8080", got)
	}
}

type socks5TestServer struct {
	ln      net.Listener
	addr    string
	targets chan string
}

func newSOCKS5TestServer(t *testing.T, user, pass string) *socks5TestServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &socks5TestServer{ln: ln, addr: ln.Addr().String(), targets: make(chan string, 4)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(conn, user, pass)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *socks5TestServer) handle(conn net.Conn, user, pass string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil || head[0] != 5 {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	if user != "" {
		if _, err := conn.Write([]byte{5, 2}); err != nil {
			return
		}
		ab := make([]byte, 2)
		if _, err := io.ReadFull(br, ab); err != nil || ab[0] != 1 {
			return
		}
		u := make([]byte, int(ab[1]))
		if _, err := io.ReadFull(br, u); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(br, pl); err != nil {
			return
		}
		p := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(br, p); err != nil {
			return
		}
		ok := string(u) == user && string(p) == pass
		status := byte(0)
		if !ok {
			status = 1
		}
		_, _ = conn.Write([]byte{1, status})
		if !ok {
			return
		}
	} else {
		_, _ = conn.Write([]byte{5, 0})
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[0] != 5 || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		n := make([]byte, 1)
		if _, err := io.ReadFull(br, n); err != nil {
			return
		}
		b := make([]byte, int(n[0]))
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	s.targets <- net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb))))
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	_, _ = br.ReadByte() // 丢弃 HTTP 请求首字节后直接回包，本测试只关心代理链路
	fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
}
