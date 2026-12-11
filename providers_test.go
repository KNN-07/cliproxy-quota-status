package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchQuotaUsesCredentialProxy(t *testing.T) {
	connects := make(chan struct{}, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "chatgpt.com:443" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
		}
		if r.Header.Get("Proxy-Authorization") != "Basic dXNlcjpwYXNz" {
			t.Error("missing proxy authentication")
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("upstream authorization exposed in CONNECT")
		}
		connects <- struct{}{}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()

	host := func(method string, _, _ any) error {
		t.Fatalf("credential proxy request reached host callback %s", method)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	for _, key := range []string{"proxy_url", "proxy-url"} {
		raw, err := json.Marshal(map[string]string{
			"access_token": "fixture-token",
			key:            "http://user:pass@" + proxy.Listener.Addr().String(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = fetchQuota(ctx, host, "codex", authEntry{}, raw)
		select {
		case <-connects:
		default:
			t.Fatalf("no proxy connection for %s", key)
		}
		if err == nil || err.Error() != "Upstream quota request failed" {
			t.Fatalf("expected a sanitized proxy error, got %v", err)
		}
	}
}

func TestCredentialHTTPSProxyRedirects(t *testing.T) {
	otherOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached a different origin")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer otherOrigin.Close()

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "quota request" || r.Method != http.MethodPost {
			t.Errorf("upstream received %s with body %q, read error %v", r.Method, body, err)
		}
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("upstream authorization missing")
		}
		switch r.URL.Path {
		case "/usage":
			http.Redirect(w, r, "/quota", http.StatusTemporaryRedirect)
		case "/quota":
			_, _ = io.WriteString(w, "quota response")
		case "/external":
			http.Redirect(w, r, otherOrigin.URL, http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	targetAddr := upstream.Listener.Addr().String()
	var connected atomic.Bool
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != targetAddr {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		connected.Store(true)
		if err := serveQuotaTestTunnel(w, targetAddr); err != nil {
			t.Errorf("proxy tunnel: %v", err)
		}
	}))
	proxy.EnableHTTP2 = true
	proxy.StartTLS()
	defer proxy.Close()

	client, err := credentialQuotaClient(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	roots.AddCert(upstream.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	headers := http.Header{"Authorization": {"Bearer fixture-token"}}
	body := []byte("quota request")
	res, err := proxiedUpstream(ctx, client, http.MethodPost, upstream.URL+"/usage", headers, body)
	if err != nil || res.StatusCode != http.StatusOK || string(res.Body) != "quota response" {
		t.Fatalf("same-origin redirect returned HTTP %d, body %q, error %v", res.StatusCode, res.Body, err)
	}
	if !connected.Load() {
		t.Fatal("upstream request did not use the HTTPS proxy")
	}

	res, err = proxiedUpstream(ctx, client, http.MethodPost, upstream.URL+"/external", headers, body)
	if err != nil || res.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("cross-origin redirect returned HTTP %d, error %v", res.StatusCode, err)
	}
}

func serveQuotaTestTunnel(w http.ResponseWriter, address string) error {
	upstream, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return err
	}
	defer upstream.Close()

	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer client.Close()

	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return err
	}
	if err := buffered.Flush(); err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.Close()
		close(done)
	}()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	<-done
	return nil
}
