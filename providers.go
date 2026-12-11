package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	codexUsageURL        = "https://chatgpt.com/backend-api/wham/usage"
	claudeUsageURL       = "https://api.anthropic.com/api/oauth/usage"
	claudeProfileURL     = "https://api.anthropic.com/api/oauth/profile"
	kimiUsageURL         = "https://api.kimi.com/coding/v1/usages"
	kimiAIUsageURL       = "https://api.kimi.ai/coding/v1/usages"
	antigravityAssistURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
)

var antigravityQuotaURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
}

type quotaData struct {
	windows      []quotaWindow
	plan         *string
	limitedUntil *time.Time
}

type upstreamResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type quotaRequester func(context.Context, string, string, http.Header, []byte) (upstreamResponse, error)

func fetchQuota(ctx context.Context, host hostCaller, provider string, entry authEntry, raw json.RawMessage) (quotaData, error) {
	credential := readObject(raw)
	if credential == nil {
		return quotaData{}, errors.New("Invalid credential file")
	}
	fields := []object{credential, subobject(credential, "metadata"), subobject(credential, "attributes"), subobject(credential, "token_data")}
	token := firstText(fieldText(fields, "accessToken", "access_token"), text(credential["token"]),
		fieldText([]object{subobject(credential, "token")}, "access_token", "accessToken"))
	if token == "" && provider == "kimi" {
		token = fieldText(fields, "api_key")
	}
	if token == "" {
		return quotaData{}, errors.New("Credential has no access token")
	}

	request := func(ctx context.Context, method, endpoint string, headers http.Header, body []byte) (upstreamResponse, error) {
		return upstream(ctx, host, method, endpoint, headers, body)
	}
	if proxy := fieldText(fields, "proxy_url", "proxy-url"); proxy != "" {
		client, err := credentialQuotaClient(proxy)
		if err != nil {
			return quotaData{}, err
		}
		defer client.CloseIdleConnections()
		request = func(ctx context.Context, method, endpoint string, headers http.Header, body []byte) (upstreamResponse, error) {
			return proxiedUpstream(ctx, client, method, endpoint, headers, body)
		}
	}

	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+token)
	var data quotaData
	var err error
	switch provider {
	case "codex":
		headers.Set("Content-Type", "application/json")
		headers.Set("User-Agent", "codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)")
		idClaims := codexIDClaims(fields)
		accountID := firstText(fieldText(fields, "chatgpt_account_id", "chatgptAccountId"),
			fieldText(idClaims, "chatgpt_account_id", "chatgptAccountId"), fieldText(fields, "account_id"))
		if accountID != "" {
			headers.Set("Chatgpt-Account-Id", accountID)
		}
		data, err = fetchUsage(ctx, request, codexUsageURL, headers, parseCodex)
		if data.plan == nil {
			data.plan = planName(strings.ToLower(firstText(fieldText(fields, "plan_type", "planType"), fieldText(idClaims, "chatgpt_plan_type", "plan_type"))))
		}
	case "claude":
		headers.Set("Content-Type", "application/json")
		headers.Set("User-Agent", "claude-cli/2.1.280 (external, cli)")
		headers.Set("Anthropic-Beta", "oauth-2025-04-20")
		usageHeaders := headers.Clone()
		usageHeaders.Set("Accept", "application/json")
		data, err = fetchUsage(ctx, request, claudeUsageURL, usageHeaders, parseClaude)
		if err == nil {
			data.plan = claudePlan(optionalProfile(ctx, request, http.MethodGet, claudeProfileURL, headers, nil))
		}
	case "antigravity":
		headers.Set("Content-Type", "application/json")
		headers.Set("User-Agent", "antigravity/hub/2.23.0 darwin/arm64")
		project := firstText(entry.ProjectID, fieldText(fields, "project_id", "projectId", "gemini_virtual_project"),
			fieldText([]object{subobject(credential, "installed"), subobject(credential, "web")}, "project_id", "projectId"))
		if project == "" {
			return quotaData{}, errors.New("Credential has no project ID")
		}
		data, err = fetchAntigravity(ctx, request, headers, project)
	case "kimi":
		endpoint := kimiEndpoint(credential, entry)
		data, err = fetchUsage(ctx, request, endpoint, headers, parseKimi)
		if err == nil {
			headers.Set("Accept", "application/json")
			profile := optionalProfile(ctx, request, http.MethodGet, strings.TrimSuffix(endpoint, "/usages")+"/me", headers, nil)
			if text(profile["user_id"]) != "" {
				data.plan = planName(text(profile["user_level_name"]))
			}
		}
	}
	return data, err
}

func fetchUsage(ctx context.Context, request quotaRequester, endpoint string, headers http.Header, parse func(object, time.Time) quotaData) (quotaData, error) {
	res, err := request(ctx, http.MethodGet, endpoint, headers, nil)
	if err != nil {
		return quotaData{}, err
	}
	now := time.Now()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return failedUsage(res, now)
	}
	data := parse(readObject(res.Body), now)
	if len(data.windows) == 0 {
		return data, errors.New("Upstream returned no quota windows")
	}
	return data, nil
}

func failedUsage(res upstreamResponse, now time.Time) (quotaData, error) {
	if res.StatusCode == http.StatusTooManyRequests {
		retry := res.Headers.Get("Retry-After")
		reset := offsetTime(retry, now)
		if reset == nil {
			if parsed, err := http.ParseTime(retry); err == nil {
				reset = utcTime(parsed)
			}
		}
		if when := future(reset, now); when != nil {
			return quotaData{limitedUntil: when}, nil
		}
	}
	return quotaData{}, fmt.Errorf("Upstream quota HTTP %d", res.StatusCode)
}

func optionalProfile(ctx context.Context, request quotaRequester, method, endpoint string, headers http.Header, body []byte) object {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	res, err := request(ctx, method, endpoint, headers, body)
	if err != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil
	}
	return readObject(res.Body)
}

func fetchAntigravity(ctx context.Context, request quotaRequester, headers http.Header, project string) (quotaData, error) {
	body, _ := json.Marshal(map[string]string{"project": project})
	var data quotaData
	seen := make(map[string]bool)
	lastErr := errors.New("Upstream returned no quota windows")
	for _, endpoint := range antigravityQuotaURLs {
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := request(attemptCtx, http.MethodPost, endpoint, headers, body)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			unavailable, err := failedUsage(res, time.Now())
			data.limitedUntil = latest(data.limitedUntil, unavailable.limitedUntil)
			if err != nil {
				lastErr = err
			}
			continue
		}

		haveGemini := false
		for _, window := range parseAntigravity(readObject(res.Body)) {
			if !seen[window.ID] {
				data.windows = append(data.windows, window)
				seen[window.ID] = true
			}
			haveGemini = haveGemini || strings.HasPrefix(window.ID, "gemini-")
		}
		if haveGemini {
			break
		}
	}
	if len(data.windows) > 0 {
		// A fallback host may throttle the quota query while another returns usable data.
		data.limitedUntil = nil
		profile := unwrapBody(optionalProfile(ctx, request, http.MethodPost, antigravityAssistURL, headers,
			[]byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`)))
		tier := firstText(text(nested(profile, "paidTier", "paid_tier")["id"]), text(nested(profile, "currentTier", "current_tier")["id"]))
		switch tier {
		case "free-tier":
			data.plan = planName("free")
		case "g1-pro-tier":
			data.plan = planName("pro")
		case "g1-ultra-tier":
			data.plan = planName("ultra")
		case "g1-ultra-lite-tier":
			data.plan = planName("ultra-lite")
		}
		return data, nil
	}
	if data.limitedUntil != nil {
		return data, nil
	}
	return data, lastErr
}

func credentialQuotaClient(proxy string) (*http.Client, error) {
	var proxyURL *url.URL
	switch strings.ToLower(proxy) {
	case "direct", "none":
		// A nil proxy URL bypasses both the host and environment proxies.
	default:
		parsed, err := url.Parse(proxy)
		if err != nil || parsed.Hostname() == "" {
			return nil, errors.New("Invalid credential proxy URL")
		}
		switch parsed.Scheme {
		case "http", "https", "socks5", "socks5h":
			proxyURL = parsed
		default:
			return nil, errors.New("Unsupported credential proxy scheme")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	return &http.Client{Transport: transport, CheckRedirect: checkQuotaRedirect}, nil
}

func checkQuotaRedirect(req *http.Request, via []*http.Request) error {
	origin := via[0].URL
	target := req.URL
	if target.Scheme != origin.Scheme || !strings.EqualFold(target.Hostname(), origin.Hostname()) || quotaOriginPort(target) != quotaOriginPort(origin) {
		return http.ErrUseLastResponse
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func quotaOriginPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch u.Scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func proxiedUpstream(ctx context.Context, client *http.Client, method, endpoint string, headers http.Header, body []byte) (upstreamResponse, error) {
	res, err := doQuotaRequest(ctx, client, method, endpoint, headers, body)
	if ctx.Err() != nil {
		return upstreamResponse{}, errors.New("Quota request timed out")
	}
	if err != nil {
		// Transport errors may include private proxy details.
		return upstreamResponse{}, errors.New("Upstream quota request failed")
	}
	return res, nil
}

func doQuotaRequest(ctx context.Context, client *http.Client, method, endpoint string, headers http.Header, body []byte) (upstreamResponse, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return upstreamResponse{}, err
	}
	req.Header = headers.Clone()
	res, err := client.Do(req)
	if err != nil {
		return upstreamResponse{}, err
	}
	defer res.Body.Close()

	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return upstreamResponse{}, err
	}
	if len(raw) > maxBody {
		return upstreamResponse{}, errors.New("Upstream quota response too large")
	}
	return upstreamResponse{StatusCode: res.StatusCode, Headers: res.Header, Body: raw}, nil
}

func upstream(ctx context.Context, host hostCaller, method, endpoint string, headers http.Header, body []byte) (upstreamResponse, error) {
	if ctx.Err() != nil {
		return upstreamResponse{}, errors.New("Quota request timed out")
	}

	// Each native host call has its own context. An explicit operation lets
	// the plugin cancel the host's HTTP request on poll timeout or shutdown.
	var operation struct {
		ID string `json:"operation_id"`
	}
	if host("host.http.operation_open", struct{}{}, &operation) != nil || operation.ID == "" {
		return upstreamResponse{}, errors.New("Could not open upstream quota request")
	}
	finished := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		_ = host("host.http.cancel", operation, nil)
		close(finished)
	})
	defer func() {
		if !stopCancel() {
			<-finished
		}
	}()

	req := struct {
		OperationID string      `json:"operation_id"`
		Method      string      `json:"method"`
		URL         string      `json:"url"`
		Headers     http.Header `json:"headers"`
		Body        []byte      `json:"body,omitempty"`
	}{operation.ID, method, endpoint, headers, body}
	var res upstreamResponse
	err := host("host.http.do", req, &res)
	if ctx.Err() != nil {
		return upstreamResponse{}, errors.New("Quota request timed out")
	}
	if err != nil {
		return upstreamResponse{}, errors.New("Upstream quota request failed")
	}
	return res, nil
}

func codexIDClaims(fields []object) []object {
	var claims []object
	for _, field := range fields {
		raw := field["id_token"]
		tokenClaims, ok := raw.(map[string]any)
		if !ok {
			value := text(raw)
			tokenClaims = readObject([]byte(value))
			if tokenClaims == nil {
				parts := strings.Split(value, ".")
				if len(parts) >= 2 {
					data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
					if err == nil {
						tokenClaims = readObject(data)
					}
				}
			}
		}
		if tokenClaims != nil {
			claims = append(claims, tokenClaims, subobject(tokenClaims, "https://api.openai.com/auth"))
		}
	}
	return claims
}

func kimiEndpoint(credential object, entry authEntry) string {
	if explicit := text(credential["domain"]); explicit != "" {
		if kimiDomain(explicit) == kimiAIUsageURL {
			return kimiAIUsageURL
		}
		return kimiUsageURL
	}
	baseURL, ok := credential["base_url"]
	if !ok {
		baseURL = credential["base-url"]
	}
	if parsed, err := url.Parse(text(baseURL)); err == nil && parsed.Hostname() != "" {
		hostname := strings.ToLower(parsed.Hostname())
		switch {
		case hostname == "kimi.ai" || strings.HasSuffix(hostname, ".kimi.ai"):
			return kimiAIUsageURL
		case hostname == "kimi.com" || strings.HasSuffix(hostname, ".kimi.com"):
			return kimiUsageURL
		}
	}
	for _, raw := range []string{text(credential["type"]), strings.ReplaceAll(firstText(entry.Provider, entry.Type), "_", "-")} {
		if endpoint := kimiDomain(raw); endpoint != "" {
			return endpoint
		}
	}
	name := strings.ToLower(entry.Name)
	if strings.Contains(name, "kimi-ai") || strings.Contains(name, "kimi.ai") {
		return kimiAIUsageURL
	}
	return kimiUsageURL
}

func kimiDomain(raw string) string {
	domain := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case domain == "ai" || domain == "kimi-ai" || domain == "kimi.ai" || strings.HasSuffix(domain, ".kimi.ai"):
		return kimiAIUsageURL
	case domain == "com" || domain == "kimi" || domain == "kimi.com" || strings.HasSuffix(domain, ".kimi.com"):
		return kimiUsageURL
	default:
		return ""
	}
}

func claudePlan(profile object) *string {
	org, account := subobject(profile, "organization"), subobject(profile, "account")
	tier := strings.ToLower(text(value(org, "rate_limit_tier", "rateLimitTier")))
	hasMax, maxOK := flag(account["has_claude_max"])
	hasPro, proOK := flag(account["has_claude_pro"])
	switch {
	case strings.EqualFold(text(org["organization_type"]), "claude_team") && strings.EqualFold(text(org["subscription_status"]), "active"):
		return planName("team")
	case strings.HasSuffix(tier, "claude_max_20x"):
		return planName("max 20x")
	case strings.HasSuffix(tier, "claude_max_5x"):
		return planName("max 5x")
	case hasMax:
		return planName("max")
	case hasPro:
		return planName("pro")
	case maxOK && proOK:
		return planName("free")
	default:
		return nil
	}
}

func flag(v any) (bool, bool) {
	switch field := v.(type) {
	case bool:
		return field, true
	case float64:
		return field != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(field)) {
		case "yes", "y", "on":
			return true, true
		case "no", "n", "off":
			return false, true
		default:
			parsed, err := strconv.ParseBool(strings.TrimSpace(field))
			return parsed, err == nil
		}
	}
	return false, false
}

func planName(value string) *string {
	value = strings.TrimSpace(value)
	if len(value) > 40 || !safeLabel.MatchString(value) || secretLike.MatchString(value) || longIdentifier.MatchString(value) {
		return nil
	}
	return &value
}
