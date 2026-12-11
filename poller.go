package main

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type hostCaller func(method string, payload, result any) error

type authEntry struct {
	Index          string    `json:"auth_index"`
	Name           string    `json:"name"`
	Type           string    `json:"type"`
	Provider       string    `json:"provider"`
	Label          string    `json:"label"`
	Status         string    `json:"status"`
	Disabled       bool      `json:"disabled"`
	Unavailable    bool      `json:"unavailable"`
	NextRetryAfter time.Time `json:"next_retry_after"`
	ProjectID      string    `json:"project_id"`
}

type authRequest struct {
	Index string `json:"auth_index"`
}

type poller struct {
	host   hostCaller
	mu     sync.Mutex
	config pollConfig
	cancel context.CancelFunc
	ready  chan struct{}
	done   chan struct{}
	cache  atomic.Pointer[quotaSnapshot]
}

func newPoller(host hostCaller) *poller {
	return &poller{host: host}
}

func (p *poller) start(cfg pollConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil && p.config.interval == cfg.interval &&
		p.config.concurrency == cfg.concurrency && p.config.showLabels == cfg.showLabels &&
		maps.Equal(p.config.providers, cfg.providers) {
		return
	}
	p.stopLocked()

	ctx, cancel := context.WithCancel(context.Background())
	p.config, p.cancel, p.done = cfg, cancel, make(chan struct{})
	p.ready = make(chan struct{})
	initial := emptySnapshot(time.Now(), cfg.interval)
	p.cache.Store(&initial)
	go p.run(ctx, cfg, p.ready, p.done)
}

// CPA can load plugins before it has loaded the auth manager. Resource
// registration happens after that setup, so take one fresh startup snapshot.
func (p *poller) resourcesReady() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready != nil {
		close(p.ready)
		p.ready = nil
	}
}

func (p *poller) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
	p.cache.Store(nil)
}

func (p *poller) stopLocked() {
	if p.cancel != nil {
		p.cancel()
		<-p.done
		p.cancel, p.ready, p.done = nil, nil, nil
	}
}

func (p *poller) snapshot() quotaSnapshot {
	if snap := p.cache.Load(); snap != nil {
		return *snap
	}
	return emptySnapshot(time.Now(), defaultInterval)
}

func (p *poller) run(ctx context.Context, cfg pollConfig, ready <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	history := make(map[string]*sampleHistory)
	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ready:
			ready = nil
		default:
		}
		p.poll(ctx, cfg, history)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-ready:
			ready = nil
			ticker.Reset(cfg.interval)
		}
	}
}

func (p *poller) poll(ctx context.Context, cfg pollConfig, history map[string]*sampleHistory) {
	var listed struct {
		Files []authEntry `json:"files"`
	}
	if p.host("host.auth.list", struct{}{}, &listed) != nil {
		return
	}

	files := make([]authEntry, 0, len(listed.Files))
	for _, entry := range listed.Files {
		provider := providerID(firstText(entry.Provider, entry.Type))
		if len(cfg.providers) == 0 || cfg.providers[provider] {
			files = append(files, entry)
		}
	}
	rows := make([]credential, len(files))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(cfg.concurrency, len(files)) {
		workers.Go(func() {
			for i := range jobs {
				if ctx.Err() == nil {
					rows[i] = p.readCredential(ctx, cfg, files[i], i)
				}
			}
		})
	}
	for i := range files {
		if ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	workers.Wait()

	if ctx.Err() == nil {
		snap := aggregate(rows, time.Now(), cfg.interval, history)
		p.cache.Store(&snap)
	}
}

func (p *poller) readCredential(parent context.Context, cfg pollConfig, entry authEntry, ordinal int) credential {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()

	index := authRequest{Index: entry.Index}
	var runtimeState struct {
		Auth authEntry `json:"auth"`
	}
	state := entry
	if entry.Index != "" && p.host("host.auth.get_runtime", index, &runtimeState) == nil && runtimeState.Auth.Index != "" {
		state = runtimeState.Auth
	}
	provider := providerID(firstText(state.Provider, state.Type, entry.Provider, entry.Type))
	row := credential{
		provider: provider,
		Label:    credentialLabel(cfg.showLabels, provider, entry.Index, ordinal, state.Label, entry.Label, state.Name, entry.Name),
		Windows:  []quotaWindow{},
	}
	disabled := state.Disabled || strings.EqualFold(state.Status, "disabled")
	var upstreamRetry *time.Time
	if !disabled && providerNames[provider] != "" {
		var auth struct {
			JSON json.RawMessage `json:"json"`
		}
		switch {
		case ctx.Err() != nil:
			row.Error = "Quota request timed out"
		case entry.Index == "" || p.host("host.auth.get", index, &auth) != nil:
			row.Error = "Credential file unavailable"
		default:
			entry.ProjectID = firstText(state.ProjectID, entry.ProjectID)
			data, err := fetchQuota(ctx, p.host, provider, entry, auth.JSON)
			row.Plan, upstreamRetry = data.plan, data.limitedUntil
			if data.windows != nil {
				row.Windows = data.windows
			}
			if err != nil {
				// fetchQuota returns fixed messages and HTTP status codes only.
				row.Error = err.Error()
			}
		}
	}

	now := time.Now()
	row.NextRetryAt = future(utcTime(state.NextRetryAfter), now)
	row.Status, row.recovery = deriveStatus(disabled, state.Unavailable, row.NextRetryAt, upstreamRetry, row.Windows, row.Error != "", now)
	if !disabled {
		for _, window := range row.Windows {
			if row.Tightest == nil || window.Remaining < *row.Tightest {
				remaining := window.Remaining
				row.Tightest = &remaining
			}
		}
	}
	return row
}

var (
	safeProvider   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
	safeIndex      = regexp.MustCompile(`^([0-9]+|[0-9a-f]{16})$`)
	emailDomain    = regexp.MustCompile(`(?i)@[a-z0-9-]+(?:\.[a-z0-9-]+)*`)
	secretLike     = regexp.MustCompile(`(?i)(eyJ[a-z0-9_-]+\.[a-z0-9_-]+|\b(?:sk-|sk_|ghp_|github_pat_|ya29\.))`)
	safeLabel      = regexp.MustCompile(`^[\pL\pN][\pL\pN ._()#-]{0,79}$`)
	longIdentifier = regexp.MustCompile(`[a-zA-Z0-9_-]{32,}`)
)

func providerID(raw string) string {
	id := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
	switch id {
	case "kimi-ai", "kimi-com":
		return "kimi"
	case "x-ai", "grok":
		return "xai"
	}
	if !safeProvider.MatchString(id) || secretLike.MatchString(id) || longIdentifier.MatchString(id) {
		return "unknown"
	}
	return id
}

func credentialLabel(show bool, provider, index string, ordinal int, labels ...string) string {
	if !safeIndex.MatchString(index) {
		index = strconv.Itoa(ordinal + 1)
	}
	if show {
		for _, label := range labels {
			label = strings.TrimSpace(label)
			if strings.Contains(label, "://") || secretLike.MatchString(label) {
				continue
			}
			label = path.Base(strings.ReplaceAll(label, "\\", "/"))
			if strings.HasSuffix(strings.ToLower(label), ".json") {
				label = label[:len(label)-len(".json")]
			}
			label = strings.TrimSpace(emailDomain.ReplaceAllString(label, ""))
			if safeLabel.MatchString(label) && !longIdentifier.MatchString(label) {
				return label
			}
		}
	}
	return provider + " #" + index
}
