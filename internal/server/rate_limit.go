// This module keeps authentication budgets separate for actual clients, including
// clients arriving through an explicitly trusted reverse proxy. For a Java reader,
// it plays the role of a small servlet-filter helper, with one synchronized map.
package server

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// attempt is one client-IP rate-limit bucket. Its zero value means this client
// has not used any of the current window's budget. The mutex on Server protects
// every read/write of these values, just like a Java synchronized block.
type attempt struct {
	count int
	until time.Time
}

// SetTrustedProxies configures which direct peers may supply client addresses.
//
// Parameters:
//   - raw: comma-separated IP literals or CIDRs, such as "127.0.0.1,::1" or
//     "10.20.0.4/32,10.20.0.5/32". Empty text trusts no proxy.
//
// Returns: nil after installing the configuration, or an error for invalid input.
// An invalid list leaves the previous configuration intact.
//
// Call this during startup, before Handler is served, like setting an immutable
// Spring bean property. Only list addresses belonging to your reverse proxies.
// Those proxies must overwrite X-Forwarded-For or append the peer address they
// actually observed; accepting an arbitrary client-supplied value is unsafe.
// Merely sending a forwarding header never makes an untrusted peer a proxy.
func (s *Server) SetTrustedProxies(raw string) error {
	var prefixes []netip.Prefix
	if strings.TrimSpace(raw) != "" {
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			prefix, err := netip.ParsePrefix(item)
			if err != nil {
				address, addressErr := netip.ParseAddr(item)
				if addressErr != nil || address.Zone() != "" {
					return errors.New("PULSE_TRUSTED_PROXIES must contain comma-separated IP addresses or CIDRs")
				}
				// Unmap gives an IPv4-mapped IPv6 spelling the same identity as IPv4.
				address = address.Unmap()
				prefix = netip.PrefixFrom(address, address.BitLen())
			} else if prefix.Addr().Is4In6() {
				// The first 96 bits introduce a mapped IPv4 address; the remaining
				// prefix bits describe the IPv4 network. A shorter prefix is ambiguous.
				if prefix.Bits() < 96 {
					return errors.New("PULSE_TRUSTED_PROXIES mapped IPv4 CIDRs need at least 96 prefix bits")
				}
				prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			prefixes = append(prefixes, prefix.Masked())
		}
	}
	s.trustedProxies = prefixes
	return nil
}

// trustedProxy checks an address against the startup-only proxy allowlist.
//
// Parameters:
//   - address: parsed, normalized IP address; no hostname lookup takes place.
//
// Returns: true if a configured IP/CIDR contains the address; otherwise false.
// netip values are small comparable value objects, much like immutable Java records.
func (s *Server) trustedProxy(address netip.Addr) bool {
	for _, prefix := range s.trustedProxies {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

// authClientIP chooses a safe rate-limit key from the connection and proxy chain.
//
// Parameters:
//   - r: incoming request, whose RemoteAddr is supplied by Go's HTTP server.
//
// Returns: the normalized client IP, or a shared fallback key for an invalid peer.
//
// X-Forwarded-For lists the original client first and successive proxies afterward.
// Walk from the trusted connection peer toward the left, stopping at the first
// untrusted address. Everything farther left could have been invented by that
// client. Missing/malformed forwarding data falls back to the direct peer, and
// untrusted connections cannot override their identity with any HTTP header.
func (s *Server) authClientIP(r *http.Request) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		// Real TCP requests include a port. An invalid synthetic request must not
		// create unlimited buckets by choosing arbitrary RemoteAddr strings.
		return "unknown-peer"
	}
	address := peer.Addr().Unmap().WithZone("")
	fallback := address.String()
	if !s.trustedProxy(address) {
		return fallback
	}
	// Values handles repeated header lines too. Bound parsing work even when this
	// helper is used outside the production server's request-header size limit.
	header := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if header == "" || len(header) > 8192 {
		return fallback
	}
	items := strings.Split(header, ",")
	if len(items) > 64 {
		return fallback
	}
	chain := make([]netip.Addr, len(items))
	for i, item := range items {
		ip, parseErr := netip.ParseAddr(strings.TrimSpace(item))
		if parseErr != nil || ip.Zone() != "" {
			return fallback
		}
		chain[i] = ip.Unmap()
	}
	for i := len(chain) - 1; i >= 0 && s.trustedProxy(address); i-- {
		address = chain[i]
	}
	return address.String()
}

// authAllowed counts login/registration attempts for the safely identified client.
//
// Parameters:
//   - r: request containing the direct peer and any trusted forwarding chain.
//
// Returns: true for at most 30 attempts per fifteen-minute window.
//
// The mutex protects the map because Go serves requests concurrently. The limit
// remains local to this process. Expired buckets are removed, and a fixed maximum
// bounds memory when many different clients attempt to sign in.
func (s *Server) authAllowed(r *http.Request) bool {
	host := s.authClientIP(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempts == nil {
		s.attempts = make(map[string]attempt)
	}
	now := time.Now()
	for k, v := range s.attempts {
		if !now.Before(v.until) {
			delete(s.attempts, k)
		}
	}
	a := s.attempts[host]
	if a.count == 0 {
		if len(s.attempts) >= 5000 {
			return false
		}
		a.until = now.Add(15 * time.Minute)
	}
	if a.count >= 30 {
		return false
	}
	a.count++
	s.attempts[host] = a
	return true
}
