package main

import (
	"math"
	"testing"
	"time"
)

func TestParseCodex(t *testing.T) {
	payload := readObject([]byte(`{
		"plan_type":"plus",
		"rate_limit":{
			"primary_window":{"used_percent":"55","limit_window_seconds":604800,"reset_at":"2026-12-13T00:00:00Z"},
			"secondary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_after_seconds":1200}
		},
		"codeReviewRateLimit":{"allowed":false,"primaryWindow":{"resetAfterSeconds":300}},
		"additional_rate_limits":[{"limit_name":"Spark","rate_limit":{"secondary_window":{"limit_window_seconds":2592000,"used_percent":25}}}]
	}`))
	data := parseCodex(payload, testNow)
	if data.plan == nil || *data.plan != "plus" || len(data.windows) != 4 {
		t.Fatalf("bad quota: %+v", data)
	}
	assertWindow(t, data.windows[0], "5h", .8, 5, utcTime(testNow.Add(20*time.Minute)))
	assertWindow(t, data.windows[1], "weekly", .45, 168, absoluteTime("2026-12-13T00:00:00Z"))
	assertWindow(t, data.windows[2], "code-review-5h", 0, 5, utcTime(testNow.Add(5*time.Minute)))
	assertWindow(t, data.windows[3], "spark-monthly-0", .75, 720, nil)
}

func TestCodexLimitedUsesActualExhaustedWindow(t *testing.T) {
	payload := readObject([]byte(`{"rate_limit":{"limit_reached":true,
		"primary_window":{"used_percent":100,"reset_after_seconds":3600},
		"secondary_window":{"used_percent":20,"reset_after_seconds":9600}}}`))
	data := parseCodex(payload, testNow)
	status, until := deriveStatus(false, true, nil, nil, data.windows, false, testNow)
	if status != "exhausted" || !sameTime(until, utcTime(testNow.Add(time.Hour))) {
		t.Fatalf("got status %s, recovery %v", status, until)
	}
}

func TestParseClaude(t *testing.T) {
	payload := readObject([]byte(`{
		"five_hour":{"utilization":16,"resets_at":"2026-12-11T11:00:00.123456789Z"},
		"seven_day":{"utilization":"44","resets_at":"2026-12-17T04:00:00+03:00"},
		"seven_day_sonnet":null,
		"iguana_necktie":{"utilization":95,"used_dollars":19,"limit_dollars":20},
		"limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable 5"}},"percent":63,"is_active":true}]
	}`))
	windows := parseClaude(payload, testNow).windows
	if len(windows) != 3 {
		t.Fatalf("windows = %+v", windows)
	}
	assertWindow(t, windows[0], "5h", .84, 5, absoluteTime("2026-12-11T11:00:00.123456789Z"))
	assertWindow(t, windows[1], "weekly", .56, 168, absoluteTime("2026-12-17T01:00:00Z"))
	assertWindow(t, windows[2], "seven-day-fable", .37, 168, nil)
	profile := readObject([]byte(`{"account":{"has_claude_max":true},"organization":{"rate_limit_tier":"default_claude_max_20x"}}`))
	if plan := claudePlan(profile); plan == nil || *plan != "max 20x" {
		t.Fatalf("Claude profile plan = %v", plan)
	}
}

func TestParseAntigravity(t *testing.T) {
	payload := readObject([]byte(`{"body":{"groups":[
		{"displayName":"Gemini Pro","buckets":[
			{"bucketId":"gemini-pro-weekly","window":"weekly","remainingFraction":"22%","resetTime":"2026-12-14T12:00:00Z"},
			{"bucket_id":"gemini-pro-5h","window":"five_hour","remaining_fraction":0.7},
			{"bucketId":"unknown","remainingFraction":null}
		]},
		{"display_name":"Claude","buckets":[{"bucketId":"claude-weekly","window":"weekly","remainingFraction":0.3}]}
	]}}`))
	windows := parseAntigravity(payload)
	if len(windows) != 3 {
		t.Fatalf("windows = %+v", windows)
	}
	assertWindow(t, windows[0], "gemini-pro-weekly", .22, 168, absoluteTime("2026-12-14T12:00:00Z"))
	assertWindow(t, windows[1], "gemini-pro-5h", .7, 5, nil)
	assertWindow(t, windows[2], "claude-weekly", .3, 168, nil)
}

func TestParseKimi(t *testing.T) {
	payload := readObject([]byte(`{
		"limits":[{"detail":{"limit":"100","remaining":"28","resetIn":"120"},"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"}}],
		"usage":{"limit":400,"used":25,"reset_at":"2026-12-12T12:30:00Z"},
		"usages":{"limit_month_total":{"used_ratio":0.2529,"reset_time":"2026-12-29T00:00:00Z"}}
	}`))
	windows := parseKimi(payload, testNow).windows
	if len(windows) != 3 {
		t.Fatalf("windows = %+v", windows)
	}
	assertWindow(t, windows[0], "limit-0", .28, 5, utcTime(testNow.Add(2*time.Minute)))
	assertWindow(t, windows[1], "weekly", .9375, 168, absoluteTime("2026-12-12T12:30:00Z"))
	assertWindow(t, windows[2], "monthly", .75, 720, absoluteTime("2026-12-29T00:00:00Z"))
}

func TestKimiEndpointUsesOnlyOfficialHosts(t *testing.T) {
	for _, tc := range []struct {
		json, want string
		entry      authEntry
	}{
		{`{"base_url":"https://proxy.attacker.invalid","type":"kimi-ai"}`, kimiAIUsageURL, authEntry{}},
		{`{"base_url":"https://api.kimi.com","domain":"ai"}`, kimiAIUsageURL, authEntry{}},
		{`{"base_url":null,"base-url":"https://api.kimi.ai"}`, kimiUsageURL, authEntry{Provider: "kimi"}},
		{`{"base-url":"https://api.kimi.ai"}`, kimiAIUsageURL, authEntry{Provider: "kimi"}},
		{`{"base_url":"https://api.kimi.ai.attacker.invalid"}`, kimiUsageURL, authEntry{Provider: "kimi"}},
	} {
		if got := kimiEndpoint(readObject([]byte(tc.json)), tc.entry); got != tc.want {
			t.Errorf("credential %s: got %s, want %s", tc.json, got, tc.want)
		}
	}
}

func assertWindow(t *testing.T, window quotaWindow, id string, remaining, hours float64, reset *time.Time) {
	t.Helper()
	if window.ID != id || math.Abs(window.Remaining-remaining) > 1e-9 || window.periodHours != hours || !sameTime(window.ResetAt, reset) {
		t.Errorf("window = %+v, want %q, remaining %g, period %g, reset %v", window, id, remaining, hours, reset)
	}
}
