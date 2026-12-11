package main

import (
	"cmp"
	"slices"
	"time"
)

type quotaSnapshot struct {
	GeneratedAt         time.Time         `json:"generated_at"`
	LastPollAt          *time.Time        `json:"last_poll_at"`
	PollIntervalSeconds int64             `json:"poll_interval_seconds"`
	Totals              totals            `json:"totals"`
	NextRecoveryAt      *time.Time        `json:"next_recovery_at"`
	Providers           []providerSummary `json:"providers"`
}

type counts struct {
	Routing   int `json:"routing"`
	Cooling   int `json:"cooling"`
	Exhausted int `json:"exhausted"`
	Disabled  int `json:"disabled"`
	Error     int `json:"error"`
}

func (c *counts) add(status string) {
	switch status {
	case "routing":
		c.Routing++
	case "cooling":
		c.Cooling++
	case "exhausted":
		c.Exhausted++
	case "disabled":
		c.Disabled++
	case "error":
		c.Error++
	}
}

type totals struct {
	Credentials int `json:"credentials"`
	counts
}

type providerSummary struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Supported        bool            `json:"supported"`
	Counts           counts          `json:"counts"`
	PrimaryWindow    *string         `json:"primary_window"`
	Windows          []pooledWindow  `json:"windows"`
	BurnPerHour      *float64        `json:"burn_per_hour"`
	ProjectedEmptyAt *time.Time      `json:"projected_empty_at"`
	BackSoon         recoverySummary `json:"back_soon"`
	NextReset        resetSummary    `json:"next_reset"`
	Credentials      []credential    `json:"credentials"`
	Error            string          `json:"error"`
}

type recoverySummary struct {
	Count int        `json:"count"`
	Until *time.Time `json:"until"`
}

type resetSummary struct {
	Count int        `json:"count"`
	At    *time.Time `json:"at"`
}

type pooledWindow struct {
	ID          string     `json:"id"`
	Label       string     `json:"label"`
	Remaining   float64    `json:"remaining"`
	NextResetAt *time.Time `json:"next_reset_at"`
}

type credential struct {
	Label       string        `json:"label"`
	Status      string        `json:"status"`
	Plan        *string       `json:"plan"`
	Windows     []quotaWindow `json:"windows"`
	Tightest    *float64      `json:"tightest"`
	NextRetryAt *time.Time    `json:"next_retry_at"`
	Error       string        `json:"error"`
	provider    string
	recovery    *time.Time
}

type quotaWindow struct {
	ID          string     `json:"id"`
	Label       string     `json:"label"`
	Remaining   float64    `json:"remaining"`
	ResetAt     *time.Time `json:"reset_at"`
	periodHours float64
	scoped      bool
	limited     bool
}

var providerNames = map[string]string{
	"codex":       "Codex",
	"claude":      "Claude",
	"antigravity": "Antigravity",
	"kimi":        "Kimi",
}

func deriveStatus(disabled, unavailable bool, retry, upstreamRetry *time.Time, windows []quotaWindow, failed bool, now time.Time) (string, *time.Time) {
	if disabled {
		return "disabled", nil
	}
	retry = future(retry, now)
	exhaustedUntil := future(upstreamRetry, now)
	for _, window := range windows {
		if window.Remaining == 0 || window.limited {
			exhaustedUntil = latest(exhaustedUntil, future(window.ResetAt, now))
		}
	}
	if exhaustedUntil != nil {
		return "exhausted", latest(exhaustedUntil, retry)
	}
	if failed {
		return "error", nil
	}
	if unavailable || retry != nil {
		return "cooling", retry
	}
	return "routing", nil
}

func emptySnapshot(now time.Time, interval time.Duration) quotaSnapshot {
	return quotaSnapshot{
		GeneratedAt:         now.UTC(),
		PollIntervalSeconds: int64(interval / time.Second),
		Providers:           []providerSummary{},
	}
}

func aggregate(rows []credential, now time.Time, interval time.Duration, histories map[string]*sampleHistory) quotaSnapshot {
	snap := emptySnapshot(now, interval)
	snap.LastPollAt = utcTime(now)
	byProvider := make(map[string][]credential)
	for _, row := range rows {
		byProvider[row.provider] = append(byProvider[row.provider], row)
		snap.Totals.Credentials++
		snap.Totals.add(row.Status)
		snap.NextRecoveryAt = earliest(snap.NextRecoveryAt, future(row.recovery, now))
	}

	for id := range histories {
		if _, present := byProvider[id]; !present {
			delete(histories, id)
		}
	}
	for id, entries := range byProvider {
		provider, primary := aggregateProvider(id, entries, now)
		if primary != nil {
			if histories[id] == nil {
				histories[id] = new(sampleHistory)
			}
			history := histories[id]
			history.append(quotaSample{at: now, window: primary.ID, remaining: primary.Remaining})
			provider.BurnPerHour, provider.ProjectedEmptyAt = history.fit(now, primary.ID, primary.Remaining)
		}
		snap.Providers = append(snap.Providers, provider)
	}
	slices.SortFunc(snap.Providers, func(a, b providerSummary) int {
		if a.Supported != b.Supported {
			if a.Supported {
				return -1
			}
			return 1
		}
		if n := cmp.Compare(len(b.Credentials), len(a.Credentials)); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return snap
}

type windowPool struct {
	pooledWindow
	count       int
	periodHours float64
	scoped      bool
	resetCount  int
}

func aggregateProvider(id string, rows []credential, now time.Time) (providerSummary, *pooledWindow) {
	name, supported := providerNames[id]
	provider := providerSummary{
		ID: id, Name: firstText(name, id), Supported: supported,
		Credentials: rows, Windows: []pooledWindow{},
	}
	pools := make(map[string]*windowPool)
	for _, row := range rows {
		provider.Counts.add(row.Status)
		if row.Status == "disabled" {
			continue
		}
		if (row.Status == "cooling" || row.Status == "exhausted") &&
			row.recovery != nil && row.recovery.After(now) && !row.recovery.After(now.Add(5*time.Hour)) {
			provider.BackSoon.Count++
			provider.BackSoon.Until = latest(provider.BackSoon.Until, row.recovery)
		}
		for _, window := range row.Windows {
			pool := pools[window.ID]
			if pool == nil {
				pool = &windowPool{
					pooledWindow: pooledWindow{ID: window.ID, Label: window.Label},
					periodHours:  window.periodHours, scoped: window.scoped,
				}
				pools[window.ID] = pool
			}
			pool.count++
			pool.Remaining += window.Remaining
			pool.periodHours = max(pool.periodHours, window.periodHours)
			if reset := future(window.ResetAt, now); reset != nil {
				switch {
				case pool.NextResetAt == nil || reset.Before(*pool.NextResetAt):
					pool.NextResetAt, pool.resetCount = reset, 1
				case reset.Equal(*pool.NextResetAt):
					pool.resetCount++
				}
			}
		}
	}
	var primary *windowPool
	for _, pool := range pools {
		pool.Remaining /= float64(pool.count)
		provider.Windows = append(provider.Windows, pool.pooledWindow)
		if primary == nil || primaryBefore(id, pool, primary) {
			primary = pool
		}
	}
	slices.SortFunc(provider.Windows, func(a, b pooledWindow) int {
		if n := cmp.Compare(pools[a.ID].periodHours, pools[b.ID].periodHours); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if provider.Counts.Error > 0 && provider.Counts.Error+provider.Counts.Disabled == len(rows) {
		provider.Error = "No active credentials could be checked"
	}
	if primary == nil {
		return provider, nil
	}
	provider.PrimaryWindow = &primary.ID
	provider.NextReset = resetSummary{Count: primary.resetCount, At: primary.NextResetAt}
	return provider, &primary.pooledWindow
}

func primaryBefore(provider string, a, b *windowPool) bool {
	if provider == "antigravity" && a.Remaining != b.Remaining {
		return a.Remaining < b.Remaining
	}
	if a.periodHours != b.periodHours {
		return a.periodHours > b.periodHours
	}
	if a.scoped != b.scoped {
		return !a.scoped
	}
	return a.ID < b.ID
}

func utcTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func future(t *time.Time, now time.Time) *time.Time {
	if t == nil || !t.After(now) {
		return nil
	}
	return t
}

func earliest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.Before(*a)) {
		return b
	}
	return a
}

func latest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.After(*a)) {
		return b
	}
	return a
}
