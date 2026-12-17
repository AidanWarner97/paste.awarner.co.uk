package main

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type rateEntry struct {
	Count int
	Until time.Time
}

type limiter struct {
	mu      sync.Mutex
	entries map[string]rateEntry
}

func (l *limiter) allow(key string, limit int, period time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string]rateEntry)
	}
	now := time.Now()
	entry := l.entries[key]
	if !now.Before(entry.Until) {
		if len(l.entries) >= 10000 {
			for k, item := range l.entries {
				if !now.Before(item.Until) {
					delete(l.entries, k)
				}
			}
			if len(l.entries) >= 10000 {
				return false
			}
		}
		entry = rateEntry{Until: now.Add(period)}
	}
	if entry.Count >= limit {
		return false
	}
	entry.Count++
	l.entries[key] = entry
	return true
}

func remoteIP(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	return ip.Unmap().String()
}

func (c config) trusted(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	for _, prefix := range c.TrustedProxies {
		if prefix.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

func (c config) clientIP(r *http.Request) string {
	ip := remoteIP(r.RemoteAddr)
	if !c.trusted(ip) {
		return ip
	}
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(chain) - 1; i >= 0; i-- {
		if !c.trusted(ip) {
			break
		}
		addr, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			return remoteIP(r.RemoteAddr)
		}
		ip = addr.Unmap().String()
	}
	return ip
}

type boundedListener struct {
	net.Listener
	slots chan struct{}
}

type countedConn struct {
	net.Conn
	once  sync.Once
	slots chan struct{}
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { <-c.slots })
	return err
}

func (l *boundedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &countedConn{Conn: conn, slots: l.slots}, nil
		default:
			conn.Close()
		}
	}
}
