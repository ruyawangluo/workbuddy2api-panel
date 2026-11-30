package upstream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// NormalizeProxy 校验并规范化代理地址。空串表示直连，返回 ("", nil)。
// 支持 http/https（Transport.Proxy）与 socks5/socks5h（自定义 DialContext）。
// 省略 scheme 时按 http 处理；socks 省略端口时补 1080。
func NormalizeProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", errors.New("proxy url contains control characters")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return "", errors.New("invalid proxy url")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https":
	case "socks5", "socks5h":
		if u.Port() == "" {
			u.Host = net.JoinHostPort(u.Hostname(), "1080")
		}
	default:
		return "", fmt.Errorf("unsupported proxy scheme %q (want http, https, socks5 or socks5h)", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", errors.New("proxy host is required")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("proxy url must not contain path, query or fragment")
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// proxyDialer 为 socks5 代理构造拨号函数（TCP 目标地址交由代理解析）。
func proxyDialer(u *url.URL) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	var auth *proxy.Auth
	if u.User != nil {
		pw, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pw}
	}
	// 复用出站拨号器：TCP 建连上限/keepalive 与直连口径一致，
	// 且 *net.Dialer 实现 proxy.ContextDialer，ctx 取消能中断建连。
	d, err := proxy.SOCKS5("tcp", u.Host, auth, newDialer())
	if err != nil {
		return nil, err
	}
	if cd, ok := d.(proxy.ContextDialer); ok {
		return cd.DialContext, nil
	}
	return func(ctx context.Context, _ string, addr string) (net.Conn, error) {
		return d.Dial("tcp", addr)
	}, nil
}

// errTransport 让「已配置但无法解析」的代理直接失败，绝不静默回落到直连
// （静默直连会让同一账号从本机 IP 出站，违背按号隔离出口的语义）。
type errTransport struct{ err error }

func (t errTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

func (c *Client) clientFor(a *auth.Auth) *http.Client {
	if a == nil || c.ProxyFor == nil {
		return c.HTTP
	}
	return c.proxyClient(c.ProxyFor(a.UID), false)
}

func (c *Client) chatClientFor(a *auth.Auth) *http.Client {
	if a == nil || c.ProxyFor == nil {
		return c.chatHTTP()
	}
	return c.proxyClient(c.ProxyFor(a.UID), true)
}

// ProxyHTTPClient 为代理 URL 构造一次性 client（登录授权链路用）。
// timeout 为本次流程的总超时；空 URL 返回 (nil, nil)。调用方结束会话后应
// CloseIdleConnections，避免短生命周期 transport 的连接池滞留。
func (c *Client) ProxyHTTPClient(raw string, timeout time.Duration) (*http.Client, error) {
	tr, err := c.proxyTransport(raw)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		return nil, nil
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// proxyTransport 克隆默认 HTTP client 的 transport 并应用代理设置。
func (c *Client) proxyTransport(raw string) (*http.Transport, error) {
	return c.proxyTransportFrom(c.HTTP, raw)
}

// proxyTransportFrom 克隆 base 的 transport 并应用代理设置，保留 chat/普通 client
// 各自的超时与连接池差异。空 URL 返回 (nil, nil)。
func (c *Client) proxyTransportFrom(base *http.Client, raw string) (*http.Transport, error) {
	normalized, err := NormalizeProxy(raw)
	if err != nil {
		return nil, err
	}
	if normalized == "" {
		return nil, nil
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return nil, errors.New("invalid proxy url")
	}
	if base == nil {
		return nil, errors.New("proxy requires an http client")
	}
	tr, ok := base.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("proxy requires *http.Transport")
	}
	clone := tr.Clone()
	switch u.Scheme {
	case "http", "https":
		clone.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		dial, err := proxyDialer(u)
		if err != nil {
			return nil, err
		}
		clone.Proxy = nil // 显式清空，避免继承环境代理变量
		clone.DialContext = dial
	}
	return clone, nil
}

// proxyClient 按代理 URL 派生独立的 *http.Transport（克隆默认 transport，
// 保留超时/连接池加固与 HTTP/2 禁用等设置）。同一代理地址复用同一 client，
// 否则每个请求都新建 transport 会持续泄漏连接池。
func (c *Client) proxyClient(raw string, chat bool) *http.Client {
	base := c.HTTP
	if chat {
		base = c.chatHTTP()
	}
	normalized, err := NormalizeProxy(raw)
	if normalized == "" && err == nil {
		return base
	}
	key := normalized
	if err != nil {
		key = "invalid\x00" + raw
	}
	if chat {
		key = "chat\x00" + key
	}

	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if c.proxyClients == nil {
		c.proxyClients = map[string]*http.Client{}
	}
	if cl, ok := c.proxyClients[key]; ok {
		return cl
	}

	timeout := base.Timeout
	if chat {
		timeout = 0 // SSE 不能有总时长上限（与 ChatHTTP 同口径）
	}
	if err != nil {
		return c.cacheProxyLocked(key, &http.Client{Timeout: timeout, Transport: errTransport{err: err}})
	}

	tr, err := c.proxyTransportFrom(base, normalized)
	if err != nil {
		return c.cacheProxyLocked(key, &http.Client{Timeout: timeout, Transport: errTransport{err: err}})
	}
	return c.cacheProxyLocked(key, &http.Client{Timeout: timeout, Transport: tr})
}

func (c *Client) cacheProxyLocked(key string, cl *http.Client) *http.Client {
	c.proxyClients[key] = cl
	return cl
}
