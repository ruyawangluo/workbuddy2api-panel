package pool

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

var (
	ErrProxyNotFound   = errors.New("proxy not found")
	ErrAccountNotFound = errors.New("account not found")
	ErrProxyDuplicate  = errors.New("proxy url already exists")
	ErrProxyNameExists = errors.New("proxy name already exists")
)

// ProxyInUseError 删除仍被账号引用的代理时返回，Count 为引用账号数。
type ProxyInUseError struct{ Count int }

func (e *ProxyInUseError) Error() string {
	return fmt.Sprintf("proxy is used by %d account(s)", e.Count)
}

// ProxyProfile 具名代理条目（含凭证，仅内存与 state.json 持有）。
type ProxyProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// ProxyView 面板展示用的代理条目：URL 已脱敏，Accounts 为引用账号数。
type ProxyView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Accounts int    `json:"accounts"`
}

// brokenProxyURL 账号引用的代理条目丢失时交给 upstream 的地址。
// scheme 非法会让请求硬失败，避免静默回落到本机 IP 直连。
const brokenProxyURL = "invalid://proxy-profile-missing"

// ProxyList 返回代理库快照（按添加顺序）。
func (p *Pool) ProxyList() []ProxyView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]ProxyView, 0, len(p.proxies))
	for i := range p.proxies {
		out = append(out, p.proxyViewLocked(&p.proxies[i]))
	}
	return out
}

// AddProxy 追加一个具名代理并立即落盘。URL 合法性由调用方先规范化校验。
func (p *Pool) AddProxy(name, raw string) (ProxyView, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ProxyView{}, errors.New("proxy url is required")
	}
	name, err := normalizeProxyName(name, raw)
	if err != nil {
		return ProxyView{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.proxies {
		if p.proxies[i].URL == raw {
			return ProxyView{}, ErrProxyDuplicate
		}
		if strings.EqualFold(p.proxies[i].Name, name) {
			return ProxyView{}, ErrProxyNameExists
		}
	}
	id, err := p.newProxyIDLocked()
	if err != nil {
		return ProxyView{}, err
	}
	p.proxies = append(p.proxies, ProxyProfile{ID: id, Name: name, URL: raw})
	p.dirty.Store(true)
	p.saveLocked()
	return p.proxyViewLocked(&p.proxies[len(p.proxies)-1]), nil
}

// UpdateProxy 修改名称或地址；raw 为空表示保持原地址（面板不回显密码）。
func (p *Pool) UpdateProxy(id, name, raw string) (ProxyView, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := p.proxyIndexByIDLocked(id)
	if idx < 0 {
		return ProxyView{}, ErrProxyNotFound
	}
	cur := &p.proxies[idx]
	newName := strings.TrimSpace(name)
	if newName == "" {
		newName = cur.Name
	}
	if len([]rune(newName)) > 40 {
		return ProxyView{}, errors.New("proxy name too long (max 40)")
	}
	newURL := cur.URL
	if v := strings.TrimSpace(raw); v != "" {
		newURL = v
	}
	for i := range p.proxies {
		if i == idx {
			continue
		}
		if p.proxies[i].URL == newURL {
			return ProxyView{}, ErrProxyDuplicate
		}
		if strings.EqualFold(p.proxies[i].Name, newName) {
			return ProxyView{}, ErrProxyNameExists
		}
	}
	cur.Name = newName
	cur.URL = newURL
	p.dirty.Store(true)
	p.saveLocked()
	return p.proxyViewLocked(cur), nil
}

// RemoveProxy 删除代理；仍被账号引用时拒绝，避免账号无声回落直连。
func (p *Pool) RemoveProxy(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := p.proxyIndexByIDLocked(id)
	if idx < 0 {
		return ErrProxyNotFound
	}
	if n := p.proxyUseCountLocked(id); n > 0 {
		return &ProxyInUseError{Count: n}
	}
	p.proxies = append(p.proxies[:idx], p.proxies[idx+1:]...)
	p.dirty.Store(true)
	p.saveLocked()
	return nil
}

// SetAccountProxy 把账号绑定到具名代理；proxyID 为空表示恢复直连。
func (p *Pool) SetAccountProxy(uid, proxyID string) (ProxyView, error) {
	proxyID = strings.TrimSpace(proxyID)
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return ProxyView{}, ErrAccountNotFound
	}
	idx := -1
	if proxyID != "" {
		idx = p.proxyIndexByIDLocked(proxyID)
		if idx < 0 {
			return ProxyView{}, ErrProxyNotFound
		}
	}
	e.proxyID = proxyID
	p.dirty.Store(true)
	p.saveLocked()
	if idx < 0 {
		return ProxyView{}, nil
	}
	return p.proxyViewLocked(&p.proxies[idx]), nil
}

// ProxyURLByID 返回代理原文（登录授权链路建 client 用）。
func (p *Pool) ProxyURLByID(id string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	idx := p.proxyIndexByIDLocked(id)
	if idx < 0 {
		return "", false
	}
	return p.proxies[idx].URL, true
}

// Proxy 返回账号当前出口代理原文（含凭证，供出站拨号）。空 = 直连。
// 账号引用的条目丢失时返回非法地址，让上游请求硬失败而不是静默直连。
func (p *Pool) Proxy(uid string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return ""
	}
	return p.proxyURLLocked(e.proxyID)
}

func (p *Pool) proxyURLLocked(id string) string {
	if id == "" {
		return ""
	}
	idx := p.proxyIndexByIDLocked(id)
	if idx < 0 {
		return brokenProxyURL
	}
	return p.proxies[idx].URL
}

func (p *Pool) proxyIndexByIDLocked(id string) int {
	for i := range p.proxies {
		if p.proxies[i].ID == id {
			return i
		}
	}
	return -1
}

func (p *Pool) proxyUseCountLocked(id string) int {
	n := 0
	for _, e := range p.byUID {
		if e.proxyID == id {
			n++
		}
	}
	return n
}

func (p *Pool) proxyViewLocked(pr *ProxyProfile) ProxyView {
	return ProxyView{
		ID:       pr.ID,
		Name:     pr.Name,
		URL:      maskProxy(pr.URL),
		Accounts: p.proxyUseCountLocked(pr.ID),
	}
}

func (p *Pool) newProxyIDLocked() (string, error) {
	for {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		id := "px_" + hex.EncodeToString(b)
		if p.proxyIndexByIDLocked(id) < 0 {
			return id, nil
		}
	}
}

func normalizeProxyName(name, raw string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = proxyDefaultName(raw)
	}
	if len([]rune(name)) > 40 {
		return "", errors.New("proxy name too long (max 40)")
	}
	return name, nil
}

func proxyDefaultName(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return "代理"
}

// migrateLegacyProxyLocked 把旧版账号级 proxy URL 收敛为共享的具名条目。
// 调用方持有写锁；返回迁移出的 ID，空 URL 返回空串。
func (p *Pool) migrateLegacyProxyLocked(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for i := range p.proxies {
		if p.proxies[i].URL == raw {
			return p.proxies[i].ID
		}
	}
	sum := sha256.Sum256([]byte(raw))
	base := "px_legacy_" + hex.EncodeToString(sum[:6])
	id := base
	for n := 2; p.proxyIndexByIDLocked(id) >= 0; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	p.proxies = append(p.proxies, ProxyProfile{ID: id, Name: proxyDefaultName(raw), URL: raw})
	return id
}

// applyProxiesLocked 用持久化条目替换代理库，跳过结构破损项。
func (p *Pool) applyProxiesLocked(list []ProxyProfile) {
	p.proxies = nil
	seen := map[string]bool{}
	for _, pr := range list {
		pr.ID = strings.TrimSpace(pr.ID)
		pr.Name = strings.TrimSpace(pr.Name)
		pr.URL = strings.TrimSpace(pr.URL)
		if pr.ID == "" || pr.URL == "" || seen[pr.ID] {
			continue
		}
		if pr.Name == "" {
			pr.Name = proxyDefaultName(pr.URL)
		}
		seen[pr.ID] = true
		p.proxies = append(p.proxies, pr)
	}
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
