package pool

import (
	"net/url"
	"strings"
)

// SetProxy 设置账号出口代理并立即落盘（空串 = 清空，恢复直连）。
// 返回 false 表示账号不存在。代理 URL 的合法性由调用方先校验。
func (p *Pool) SetProxy(uid, raw string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.proxy = strings.TrimSpace(raw)
	p.dirty.Store(true)
	p.saveLocked()
	return true
}

// Proxy 返回账号代理 URL 原文（含凭证，供出站拨号）。空 = 直连。
func (p *Pool) Proxy(uid string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.proxy
	}
	return ""
}

// maskProxy 面板展示用：保留 scheme/user/host，密码替换为 xxxxx。
func maskProxy(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "（代理地址无效）"
	}
	return u.Redacted()
}
