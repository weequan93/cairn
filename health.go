package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"
)

// checkHealth asks the server on this host, as a container health check does.
// It fails when the server hangs or, unless only its life matters, when it
// cannot store logs.
func checkHealth(ctx context.Context, c configuration) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	host := c.Host
	if ip := net.ParseIP(host); ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil {
			host = "::1"
		}
	}
	scheme, path := "http", "/readyz"
	if c.Cert != "" {
		scheme = "https"
	}
	if c.Live {
		path = "/healthz"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, strconv.Itoa(c.Port))+path, nil)
	if err != nil {
		return err
	}
	// The certificate names the public host. Nothing secret is sent or believed.
	client := &http.Client{CheckRedirect: noRedirect, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s with status %d", path, resp.StatusCode)
	}
	return nil
}
