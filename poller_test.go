package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCredentialLabel(t *testing.T) {
	for _, tc := range []struct {
		show   bool
		index  string
		labels []string
		want   string
	}{
		{false, "abc123def456abc1", []string{"alice@example.com"}, "codex #abc123def456abc1"},
		{true, "2", []string{"alice@example.com"}, "alice"},
		{true, "2", []string{`C:\auth\codex-alice@example.net.JSON`}, "codex-alice"},
		{true, "2", []string{"/etc/auth/project-sandbox.json"}, "project-sandbox"},
		{true, "2", []string{"@example.net", "Admin Team.json"}, "Admin Team"},
		{true, "2", []string{"sk-token", "eyJfake.jwt.signature"}, "codex #2"},
		{true, "user@example.org", []string{"https://example.org/auth.json"}, "codex #5"},
	} {
		if got := credentialLabel(tc.show, "codex", tc.index, 4, tc.labels...); got != tc.want {
			t.Errorf("show=%v, labels=%v: got %q, want %q", tc.show, tc.labels, got, tc.want)
		}
	}
}

func TestPluginConfig(t *testing.T) {
	yaml := []byte("id: quota-status\nenabled: true\npoll-interval: 10s\npoll-concurrency: 3\nshow-labels: true\nproviders: [codex, kimi-ai]\n")
	raw, _ := json.Marshal(map[string][]byte{"config_yaml": yaml})
	cfg, err := parseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.interval != time.Minute || cfg.concurrency != 3 || !cfg.showLabels ||
		len(cfg.providers) != 2 || !cfg.providers["codex"] || !cfg.providers["kimi"] {
		t.Fatalf("config = %+v", cfg)
	}
	cfg, err = parseConfig(nil)
	if err != nil || cfg.interval != defaultInterval || cfg.concurrency != defaultConcurrency || cfg.showLabels || len(cfg.providers) != 0 {
		t.Fatalf("defaults = %+v, err = %v", cfg, err)
	}
}

func TestPollerReadOnlyAndSanitized(t *testing.T) {
	rpc := func(method string, req, out any) error {
		var value string
		switch method {
		case "host.auth.list":
			value = `{"files":[
				{"provider":"codex","auth_index":"1","label":"alice@example.org","name":"/private/auth/alice@example.org.json"},
				{"provider":"claude","auth_index":"2","disabled":true},
				{"provider":"padded","auth_index":"3"},
				{"provider":"gemini","auth_index":"4","unavailable":true}
			]}`
		case "host.auth.get_runtime":
			switch req.(authRequest).Index {
			case "1":
				value = `{"auth":{"auth_index":"1","provider":"codex","label":"alice@example.org"}}`
			case "2":
				value = `{"auth":{"auth_index":"2","provider":"claude","status":"disabled"}}`
			case "4":
				value = `{"auth":{"auth_index":"4","provider":"gemini","unavailable":true}}`
			default:
				t.Errorf("unexpected runtime credential: %+v", req)
			}
		case "host.auth.get":
			if req.(authRequest).Index != "1" {
				t.Errorf("unexpected credential lookup: %+v", req)
			}
			value = `{"json":{"access_token":"fixture-only-token","account_id":"test-account","plan_type":"plus"}}`
		case "host.http.operation_open":
			value = `{"operation_id":"1"}`
		case "host.http.do":
			raw, _ := json.Marshal(req)
			var call struct {
				URL     string
				Method  string
				Headers http.Header
			}
			if err := json.Unmarshal(raw, &call); err != nil {
				return err
			}
			if call.URL != codexUsageURL || call.Method != http.MethodGet ||
				call.Headers.Get("Chatgpt-Account-Id") != "test-account" ||
				call.Headers.Get("Authorization") != "Bearer fixture-only-token" {
				t.Errorf("wrong quota request: %+v", call)
			}
			*out.(*upstreamResponse) = upstreamResponse{StatusCode: 200, Body: []byte(`{"rate_limit":{"primary_window":{"used_percent":12}}}`)}
			return nil
		default:
			t.Errorf("unexpected method %s", method)
			return errors.New("unexpected method")
		}
		return json.Unmarshal([]byte(value), out)
	}
	p := newPoller(rpc)
	cfg := pollConfig{interval: defaultInterval, concurrency: 2, showLabels: true, providers: map[string]bool{"codex": true, "claude": true, "gemini": true}}
	p.poll(context.Background(), cfg, make(map[string]*sampleHistory))

	snap := p.snapshot()
	if snap.Totals != (totals{Credentials: 3, counts: counts{Routing: 1, Cooling: 1, Disabled: 1}}) {
		t.Fatalf("totals = %+v", snap.Totals)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"fixture-only-token", "@example.org", "test-account", "/private/auth/", "padded"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("response exposed %q", private)
		}
	}
}

func TestUpstreamTimeoutCancelsNativeOperation(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rpc := func(method string, _, result any) error {
		switch method {
		case "host.http.operation_open":
			return json.Unmarshal([]byte(`{"operation_id":"op"}`), result)
		case "host.http.do":
			close(started)
			<-canceled
			return context.Canceled
		case "host.http.cancel":
			once.Do(func() { close(canceled) })
			return nil
		default:
			return errors.New("unexpected method")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	_, err := upstream(ctx, rpc, http.MethodGet, codexUsageURL, nil, nil)
	if err == nil || err.Error() != "Quota request timed out" {
		t.Fatalf("upstream result was %v", err)
	}
}

func TestManagementRoutes(t *testing.T) {
	raw, err := handleMethod("management.register", nil)
	if err != nil {
		t.Fatal(err)
	}
	var registration struct {
		Result struct {
			Resources []resourceRoute
			Routes    []any
		}
	}
	if err := json.Unmarshal(raw, &registration); err != nil {
		t.Fatal(err)
	}
	if got := registration.Result.Resources; len(got) != 2 || got[0] != (resourceRoute{Path: "/view", Menu: "Quota status"}) ||
		got[1].Path != "/api/quota" || registration.Result.Routes != nil {
		t.Fatalf("registration = %s", raw)
	}

	raw, err = handleMethod("management.handle", []byte(`{"Method":"GET","Path":"/v0/resource/plugins/quota-status/api/quota"}`))
	if err != nil {
		t.Fatal(err)
	}
	var reply struct{ Result managementResponse }
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	res := reply.Result
	if res.StatusCode != 200 || res.Headers.Get("Cache-Control") != "no-store" || !json.Valid(res.Body) {
		t.Fatalf("management response = %+v", res)
	}
}
