package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
