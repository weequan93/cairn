package main

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Alert webhooks are addresses that tenant administrators choose and that this
// server calls. The default tenant belongs to the operator of the instance and
// may reach local services; every other tenant is limited to public HTTPS.

var errPrivateAddress = errors.New("webhook address is not public")

// Ranges that are not reachable over the public internet, or that embed an
// address which might not be, beyond what netip already classifies.
var reservedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier NAT, some cloud metadata
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"), // Teredo
	netip.MustParsePrefix("2002::/16"), // 6to4
	netip.MustParsePrefix("fec0::/10"),
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, prefix := range reservedRanges {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func ownTenant(tenant string) bool { return tenantOrDefault(tenant) == "tenant_default" }

func checkWebhook(tenant, target, secret string) error {
	u, err := url.Parse(target)
	if err == nil && u.User == nil && u.Fragment == "" {
		if service := chatService(u); service != "" {
			return checkChatWebhook(service, u) // these bring their own proof in the address
		}
	}
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || secret == "" {
		return invalid("Webhook URL must be HTTPS and require a secret")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ownTenant(tenant) {
		if u.Scheme == "https" || u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost") {
			return nil
		}
		return invalid("Webhook URL must be HTTPS or loopback HTTP and require a secret")
	}
	ip, err := netip.ParseAddr(host)
	if u.Scheme != "https" || host == "localhost" || strings.HasSuffix(host, ".localhost") || err == nil && !publicAddress(ip) {
		return invalid("Webhook URL must be a public HTTPS address")
	}
	return nil
}

// publicClient checks the address actually being dialled, after name
// resolution, so a hostname cannot lead into the server's own network. It uses
// no proxy, which would otherwise resolve the name out of sight of this check.
func publicClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil || !publicAddress(target.Addr()) {
			return errPrivateAddress
		}
		return nil
	}}
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect, Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true}}
}

// A redirect could move a signed request to an unreviewed host or transport.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
