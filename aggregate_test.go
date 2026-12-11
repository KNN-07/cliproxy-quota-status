package main

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

func TestDeriveStatus(t *testing.T) {
	soon, later := utcTime(testNow.Add(time.Hour)), utcTime(testNow.Add(2*time.Hour))
	past := utcTime(testNow.Add(-time.Hour))
	tests := []struct {
		name                          string
		disabled, unavailable, failed bool
		retry, upstream               *time.Time
		windows                       []quotaWindow
		status                        string
		recovery                      *time.Time
	}{
		{name: "usable", status: "routing"},
		{name: "disabled wins", disabled: true, unavailable: true, upstream: soon, failed: true, status: "disabled"},
		{name: "cooldown while quota available", unavailable: true, retry: soon, windows: []quotaWindow{{Remaining: .5}}, status: "cooling", recovery: soon},
		{name: "runtime unavailable without retry", unavailable: true, status: "cooling"},
		{name: "future retry alone", retry: soon, status: "cooling", recovery: soon},
		{name: "elapsed retry and reset", retry: past, windows: []quotaWindow{{Remaining: 0, ResetAt: past}}, status: "routing"},
		{name: "zero with unknown reset", windows: []quotaWindow{{Remaining: 0}}, status: "routing"},
		{name: "all exhausted windows must recover", unavailable: true, retry: soon, windows: []quotaWindow{{Remaining: 0, ResetAt: soon}, {Remaining: 0, ResetAt: later}}, status: "exhausted", recovery: later},
		{name: "explicit upstream limit with reset", upstream: soon, status: "exhausted", recovery: soon},
		{name: "fetch failed while unavailable", unavailable: true, retry: soon, failed: true, status: "error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, at := deriveStatus(tc.disabled, tc.unavailable, tc.retry, tc.upstream, tc.windows, tc.failed, testNow)
			if status != tc.status || !sameTime(at, tc.recovery) {
				t.Fatalf("got (%q, %v), want (%q, %v)", status, at, tc.status, tc.recovery)
			}
		})
	}
}

func TestAggregate(t *testing.T) {
	after := func(hours int) *time.Time { return utcTime(testNow.Add(time.Duration(hours) * time.Hour)) }
	weekly := func(remaining float64, reset *time.Time) quotaWindow {
		return quotaWindow{ID: "weekly", Label: "Weekly", Remaining: remaining, ResetAt: reset, periodHours: 168}
	}
	rows := []credential{
		{provider: "codex", Status: "routing", Windows: []quotaWindow{weekly(.8, after(3)), {ID: "5h", Remaining: .7, ResetAt: after(1), periodHours: 5}}},
		{provider: "codex", Status: "cooling", recovery: after(2), Windows: []quotaWindow{weekly(.4, after(3))}},
		{provider: "codex", Status: "exhausted", recovery: after(5), Windows: []quotaWindow{weekly(0, after(5))}},
		{provider: "codex", Status: "exhausted", recovery: after(7), Windows: []quotaWindow{weekly(0, after(7))}},
		{provider: "codex", Status: "disabled", recovery: nil, Windows: []quotaWindow{weekly(1, after(1))}},
		{provider: "claude", Status: "error"},
		{provider: "gemini", Status: "routing"},
		{provider: "gemini", Status: "cooling", recovery: after(1)},
	}
	data := aggregate(rows, testNow, defaultInterval, make(map[string]*sampleHistory))
	if data.Totals.Credentials != 8 || data.Totals.counts != (counts{Routing: 2, Cooling: 2, Exhausted: 2, Disabled: 1, Error: 1}) {
		t.Fatalf("totals = %+v", data.Totals)
	}
	if !sameTime(data.NextRecoveryAt, after(1)) || !sameTime(data.LastPollAt, &testNow) {
		t.Fatalf("next recovery or last poll incorrect: %+v", data)
	}
	if len(data.Providers) != 3 || data.Providers[0].ID != "codex" || data.Providers[1].ID != "claude" || data.Providers[2].ID != "gemini" {
		t.Fatalf("provider order incorrect: %+v", data.Providers)
	}
	p := data.Providers[0]
	if p.PrimaryWindow == nil || *p.PrimaryWindow != "weekly" || len(p.Windows) != 2 {
		t.Fatalf("primary window incorrect: %+v", p)
	}
	if math.Abs(p.Windows[1].Remaining-.30) > 1e-9 {
		t.Fatalf("pooled weekly remaining = %v", p.Windows[1].Remaining)
	}
	if p.BackSoon.Count != 2 || !sameTime(p.BackSoon.Until, after(5)) {
		t.Fatalf("back soon = %+v", p.BackSoon)
	}
	if p.NextReset.Count != 2 || !sameTime(p.NextReset.At, after(3)) || !sameTime(p.Windows[1].NextResetAt, after(3)) {
		t.Fatalf("next reset = %+v, window = %+v", p.NextReset, p.Windows[1])
	}
	gemini := data.Providers[2]
	if gemini.Supported || gemini.PrimaryWindow != nil || gemini.Windows == nil || len(gemini.Windows) != 0 {
		t.Fatalf("status-only provider = %+v", gemini)
	}
}

func TestAggregateAntigravityPrimary(t *testing.T) {
	provider, _ := aggregateProvider("antigravity", []credential{{Status: "routing", Windows: []quotaWindow{
		{ID: "claude-5h", Remaining: .2, periodHours: 5}, {ID: "gemini-weekly", Remaining: .4, periodHours: 168},
	}}}, testNow)
	if provider.PrimaryWindow == nil || *provider.PrimaryWindow != "claude-5h" {
		t.Fatalf("primary window = %v", provider.PrimaryWindow)
	}
}

func TestEmptySnapshotContract(t *testing.T) {
	body, err := json.Marshal(emptySnapshot(testNow, defaultInterval))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"generated_at":"2026-12-11T08:00:00Z","last_poll_at":null,"poll_interval_seconds":300,"totals":{"credentials":0,"routing":0,"cooling":0,"exhausted":0,"disabled":0,"error":0},"next_recovery_at":null,"providers":[]}`
	if string(body) != want {
		t.Fatalf("unexpected initial JSON: %s", body)
	}
}

func TestBurnRate(t *testing.T) {
	h := new(sampleHistory)
	at := func(ago time.Duration) time.Time { return testNow.Add(-ago) }
	h.append(quotaSample{at: at(7 * time.Hour), window: "weekly", remaining: .3})
	h.append(quotaSample{at: at(2 * time.Hour), window: "weekly", remaining: .8})
	h.append(quotaSample{at: at(30 * time.Minute), window: "weekly", remaining: .65})
	h.append(quotaSample{at: testNow, window: "weekly", remaining: .6})
	burn, empty := h.fit(testNow, "weekly", .6)
	if burn == nil || math.Abs(*burn-.1) > 1e-9 || empty == nil || math.Abs(empty.Sub(testNow.Add(6*time.Hour)).Seconds()) > .001 {
		t.Fatalf("burn = %v, empty = %v", burn, empty)
	}
	h.append(quotaSample{at: at(-time.Hour), window: "5h", remaining: .2})
	if burn, empty := h.fit(at(-time.Hour), "5h", .2); burn != nil || empty != nil {
		t.Fatalf("new window had history: burn = %v, empty = %v", burn, empty)
	}
	h.append(quotaSample{at: at(-2 * time.Hour), window: "5h", remaining: .4})
	if burn, empty := h.fit(at(-2*time.Hour), "5h", .4); burn == nil || *burn != 0 || empty != nil {
		t.Fatalf("growing quota: burn = %v, empty = %v", burn, empty)
	}
}

func TestHistoryBounds(t *testing.T) {
	h := new(sampleHistory)
	for i := range historyCapacity + 2 {
		h.append(quotaSample{at: testNow.Add(time.Duration(i) * time.Minute), window: "weekly", remaining: .5})
	}
	if h.size != historyCapacity || h.head != 2 {
		t.Fatalf("ring size = %d, head = %d", h.size, h.head)
	}
	h.append(quotaSample{at: testNow.Add(3 * historyRetention), window: "weekly", remaining: .5})
	if h.size != 1 {
		t.Fatalf("old samples not expired: %d", h.size)
	}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
