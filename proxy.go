package main

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// parseProxies reads the networks whose X-Forwarded-For header is believed.
func parseProxies(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range list {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, fmt.Errorf("trusted_proxies: %q is not a CIDR range", item)
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("trusted_proxies: %q would let anyone choose their address", item)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func trustedProxy(proxies []netip.Prefix, ip netip.Addr) bool {
	for _, p := range proxies {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP is the address of the caller. Each proxy appends the address it saw,
// so the header is read from the right and only while the hop is trusted: what
// the caller wrote on the left is never used.
func clientIP(proxies []netip.Prefix, remote string, forwarded []string) string {
	direct := ipOf(remote)
	ip, err := netip.ParseAddr(direct)
	if err != nil || !trustedProxy(proxies, ip.Unmap()) {
		return direct
	}
	ip = ip.Unmap()
	hops := strings.Split(strings.Join(forwarded, ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		next, err := netip.ParseAddr(hop)
		if err != nil {
			// A proxy may be set to include the port.
			withPort, portErr := netip.ParseAddrPort(hop)
			if portErr != nil {
				break
			}
			next = withPort.Addr()
		}
		ip = next.Unmap().WithZone("")
		if !trustedProxy(proxies, ip) {
			break
		}
	}
	return ip.String()
}

// behindProxies makes the rest of the server see the caller's own address.
func (a *application) behindProxies(next http.Handler) http.Handler {
	if len(a.options.Proxies) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(a.options.Proxies, r.RemoteAddr, r.Header.Values("X-Forwarded-For"))
		if ip != ipOf(r.RemoteAddr) {
			r2 := *r
			r2.RemoteAddr = net.JoinHostPort(ip, "0")
			r = &r2
		}
		next.ServeHTTP(w, r)
	})
}
