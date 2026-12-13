package realtime

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

var errBadHost = errors.New("invalid host")

// NormalizeHost lowers the host, strips port and trailing dot, and rejects IP literals.
func NormalizeHost(h string) (string, error) {
	for i := 0; i < len(h); i++ {
		if h[i] >= 0x80 {
			return "", errBadHost
		}
	}
	h = strings.ToLower(h)
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		port := h[i+1:]
		n, perr := strconv.ParseUint(port, 10, 16)
		if strings.Contains(h[:i], ":") || perr != nil || n == 0 || port[0] == '0' {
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

// HostPolicy entries must be normalized; build it with NewHostPolicy.
type HostPolicy struct {
	Suffixes, Exact []string
	Single          string
	Open            bool // any valid host; only for a fixed upstream with no allowlist
}

// NewHostPolicy normalizes entries and errors on any invalid one.
func NewHostPolicy(suffixes, exact []string, single string) (HostPolicy, error) {
	var p HostPolicy
	for _, s := range suffixes {
		n, err := NormalizeHost(strings.Trim(strings.TrimSpace(s), "."))
		if err != nil {
			return HostPolicy{}, fmt.Errorf("host suffix %q: %w", s, err)
		}
		p.Suffixes = append(p.Suffixes, "."+n)
	}
	for _, e := range exact {
		n, err := NormalizeHost(strings.TrimSpace(e))
		if err != nil {
			return HostPolicy{}, fmt.Errorf("host %q: %w", e, err)
		}
		p.Exact = append(p.Exact, n)
	}
	if single != "" {
		n, err := NormalizeHost(strings.TrimSpace(single))
		if err != nil {
			return HostPolicy{}, fmt.Errorf("single host %q: %w", single, err)
		}
		p.Single = n
	}
	return p, nil
}

func (p HostPolicy) Allow(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	if p.Single != "" {
		return h == p.Single
	}
	if p.Open {
		return true
	}
	if slices.Contains(p.Exact, h) {
		return true
	}
	for _, s := range p.Suffixes {
		if len(h) > len(s) && strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// FirstNonLoopbackIP is the default callback address host for a gateway.
func FirstNonLoopbackIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	return "127.0.0.1"
}
