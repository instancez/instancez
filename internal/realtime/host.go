package realtime

import (
	"errors"
	"net"
	"net/netip"
	"strings"
)

var errBadHost = errors.New("invalid host")

// NormalizeHost lowers the host, strips port and trailing dot, and rejects IP literals.
func NormalizeHost(h string) (string, error) {
	h = strings.ToLower(h)
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		port := h[i+1:]
		if strings.Contains(h[:i], ":") || port == "" || len(port) > 5 || !allDigits(port) {
			return "", errBadHost
		}
		h = h[:i]
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return "", errBadHost
	}
	if _, err := netip.ParseAddr(h); err == nil || net.ParseIP(h) != nil {
		return "", errBadHost
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if !validLabel(l) {
			return "", errBadHost
		}
	}
	if allDigits(labels[len(labels)-1]) {
		return "", errBadHost
	}
	return h, nil
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

type HostPolicy struct {
	Suffixes, Exact []string
	Single          string
}

func (p HostPolicy) Allow(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	if p.Single != "" {
		return h == normalizeEntry(p.Single)
	}
	for _, e := range p.Exact {
		if h == normalizeEntry(e) {
			return true
		}
	}
	for _, s := range p.Suffixes {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if s[0] != '.' {
			s = "." + s
		}
		if len(h) > len(s) && strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

func normalizeEntry(e string) string {
	n, err := NormalizeHost(strings.TrimSpace(e))
	if err != nil {
		return ""
	}
	return n
}
