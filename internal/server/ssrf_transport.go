// Package server — изолированные HTTP-серверы SiteForge Go: API/редактор
// (127.0.0.1:8787, сессионный токен и проверки Host/Origin), Preview
// (127.0.0.1:8788, статика только из working/ с CSP frame-ancestors) и
// SSRF-безопасный сетевой клиент для краулера и локализатора ассетов
// (Шаг 05, SPEC_v3.md §2, CRITICAL_REQUIREMENTS.md §4).
package server

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"
)

// SSRFChecker — валидация IP-адресов непосредственно перед TCP-соединением.
// Control каждого соединения Transport получает уже разрешённый DNS адрес,
// поэтому проверка защищает и от DNS rebinding, и от HTTP-редиректов
// (каждый редирект — новое соединение через тот же DialContext).
type SSRFChecker struct {
	mu      sync.RWMutex
	allowed []*net.IPNet
}

var (
	// cgnatNet — RFC 6598 shared address space (100.64.0.0/10); включает
	// облачные metadata-эндпоинты вида 100.100.100.200 (Aliyun).
	cgnatNet = net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}
	// broadcastIPv4 — широковещательный адрес.
	broadcastIPv4 = net.IPv4(255, 255, 255, 255)
)

// NewSSRFChecker создаёт фильтр с пустым списком разрешений: по умолчанию
// блокируются все приватные и служебные диапазоны.
func NewSSRFChecker() *SSRFChecker {
	return &SSRFChecker{}
}

// Allow явно разрешает сеть (CIDR) в обход SSRF-фильтра. Предназначен для
// локальных тестовых фикстур (Шаг 06) и явно разрешённых интеграций;
// применение — осознанное, список видим в коде инициализации.
func (c *SSRFChecker) Allow(cidr string) error {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("ssrf: некорректный CIDR %q: %w", cidr, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allowed = append(c.allowed, network)
	return nil
}

// CheckIP возвращает nil, если подключение к ip разрешено, иначе — ошибку
// с указанием причины блокировки.
func (c *SSRFChecker) CheckIP(ip net.IP) error {
	v4 := ip.To4()
	if v4 != nil {
		ip = v4 // нормализация IPv4-mapped IPv6 (::ffff:127.0.0.1)
	}

	c.mu.RLock()
	for _, network := range c.allowed {
		if network.Contains(ip) {
			c.mu.RUnlock()
			return nil
		}
	}
	c.mu.RUnlock()

	switch {
	case ip.IsLoopback():
		return fmt.Errorf("ssrf: loopback-адрес %s заблокирован", ip)
	case ip.IsPrivate():
		return fmt.Errorf("ssrf: приватный адрес %s заблокирован", ip)
	case ip.IsLinkLocalUnicast():
		return fmt.Errorf("ssrf: link-local адрес %s (cloud metadata?) заблокирован", ip)
	case ip.IsLinkLocalMulticast() || ip.IsMulticast():
		return fmt.Errorf("ssrf: multicast-адрес %s заблокирован", ip)
	case ip.IsUnspecified():
		return fmt.Errorf("ssrf: unspecified-адрес %s заблокирован", ip)
	case v4 != nil && cgnatNet.Contains(v4):
		return fmt.Errorf("ssrf: адрес %s из shared-диапазона RFC 6598 заблокирован", ip)
	case v4 != nil && v4.Equal(broadcastIPv4):
		return fmt.Errorf("ssrf: broadcast-адрес %s заблокирован", ip)
	}
	return nil
}

// Transport возвращает SSRF-безопасный http.Transport: DNS-резолв выполняется
// внутри диалера, а Control валидирует разрешённый адрес непосредственно
// перед созданием сокета каждого соединения.
func (c *SSRFChecker) Transport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("ssrf: некорректный адрес соединения %q: %w", address, err)
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("ssrf: адрес соединения %q не является IP", host)
			}
			return c.CheckIP(ip)
		},
	}
	return &http.Transport{
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
}

// Client возвращает SSRF-безопасный http.Client (краулер, локализатор ассетов).
func (c *SSRFChecker) Client(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: c.Transport(),
		Timeout:   timeout,
	}
}
