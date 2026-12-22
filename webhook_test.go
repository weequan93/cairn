package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicAddress(t *testing.T) {
	for address, public := range map[string]bool{
		"93.184.216.34": true, "2606:4700::1111": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.100.100.200": false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false,
		"::ffff:127.0.0.1": false, "fd00::1": false, "fe80::1": false, "64:ff9b::7f00:1": false, "2002:7f00:1::": false,
	} {
		if got := publicAddress(netip.MustParseAddr(address)); got != public {
			t.Error(address, "public:", got)
		}
	}
}

// Only the operator's own tenant may send alerts to this machine or its network.
func TestTenantWebhookCannotReachTheServerNetwork(t *testing.T) {
	s := testStore(t, t.TempDir())
	addOtherTenant(t, s)
	a := newApplication(s, appOptions{})
	for _, target := range []string{"http://127.0.0.1:9/x", "https://127.0.0.1/x", "https://localhost/x", "https://10.0.0.5/x", "https://[::1]/x", "http://example.com/x"} {
		if err := checkWebhook(otherTenant, target, "secret"); err == nil {
			t.Error("accepted", target)
		}
	}
	if err := checkWebhook(otherTenant, "https://hooks.example.com/x", "secret"); err != nil {
		t.Error(err)
	}
	if err := checkWebhook("tenant_default", "http://127.0.0.1:9/x", "secret"); err != nil {
		t.Error("the operator lost loopback webhooks", err)
	}

	// A rule saved earlier, or a public name that resolves inward, is stopped at connect time.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	err := a.deliverAlert("event-1", otherTenant, server.URL, "secret", "firing", 1, "rule-1", time.Now())
	if err == nil || calls.Load() != 0 {
		t.Fatal("a tenant webhook reached a local service", err, calls.Load())
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatal("the error describes the server's network:", err)
	}
	if err := a.deliverAlert("event-2", "tenant_default", server.URL, "secret", "firing", 1, "rule-1", time.Now()); err != nil || calls.Load() != 1 {
		t.Fatal("the operator's webhook stopped working", err)
	}
}
