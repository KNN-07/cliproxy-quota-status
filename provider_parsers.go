package main

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type object = map[string]any

func readObject(raw []byte) object {
	var result object
	if json.Unmarshal(raw, &result) == nil {
		return result
	}
	var wrapped string
	if json.Unmarshal(raw, &wrapped) == nil && json.Unmarshal([]byte(wrapped), &result) == nil {
		return result
	}
	return nil
}

func unwrapBody(payload object) object {
	if body := subobject(payload, "body"); body != nil {
		return body
	}
	if body := readObject([]byte(text(payload["body"]))); body != nil {
		return body
	}
	return payload
}

func value(fields object, keys ...string) any {
	for _, key := range keys {
		if fields[key] != nil {
			return fields[key]
		}
	}
	return nil
}

func subobject(fields object, key string) object {
	out, _ := fields[key].(map[string]any)
	return out
}

func nested(fields object, keys ...string) object {
	out, _ := value(fields, keys...).(map[string]any)
	return out
}

func array(fields object, keys ...string) []any {
	out, _ := value(fields, keys...).([]any)
	return out
}

func text(value any) string {
	out, _ := value.(string)
	return strings.TrimSpace(out)
}

func firstText(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func fieldText(fields []object, keys ...string) string {
	for _, field := range fields {
		for _, key := range keys {
			if found := text(field[key]); found != "" {
				return found
			}
		}
	}
	return ""
}

func number(value any) (float64, bool) {
	var n float64
	switch v := value.(type) {
	case float64:
		n = v
	case string:
		var err error
		n, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func absoluteTime(values ...any) *time.Time {
	for _, value := range values {
		if parsed, err := time.Parse(time.RFC3339Nano, text(value)); err == nil {
			return utcTime(parsed)
		}
		epoch, ok := number(value)
		if !ok || epoch <= 0 {
			continue
		}
		if epoch < 1e11 {
			epoch *= 1000
		}
		// time.Time marshals years in the RFC3339 four-digit range.
		if epoch < 253402300800000 {
			return utcTime(time.UnixMilli(int64(epoch)))
		}
	}
	return nil
}

func offsetTime(value any, now time.Time) *time.Time {
	seconds, ok := number(value)
	if !ok || seconds <= 0 || seconds >= float64(math.MaxInt64)/float64(time.Second) {
		return nil
	}
	return utcTime(now.Add(time.Duration(seconds * float64(time.Second))))
}

func fraction(remaining float64) float64 {
	return max(0, min(1, remaining))
}

var nonID = regexp.MustCompile(`[^a-z0-9]+`)

func stableID(label, fallback string) string {
	id := strings.Trim(nonID.ReplaceAllString(strings.ToLower(label), "-"), "-")
	if id == "" || len(id) > 88 {
		return fallback
	}
	return id
}

func parseCodex(payload object, now time.Time) quotaData {
	data := quotaData{plan: planName(strings.ToLower(text(value(payload, "plan_type", "planType"))))}
	data.windows = appendCodexWindows(data.windows, nested(payload, "rate_limit", "rateLimit"), now, "", "", "")
	data.windows = appendCodexWindows(data.windows, nested(payload, "code_review_rate_limit", "codeReviewRateLimit"), now, "code-review-", "Code review", "")
	for i, item := range array(payload, "additional_rate_limits", "additionalRateLimits") {
		limit, _ := item.(map[string]any)
		fallback := "Additional " + strconv.Itoa(i+1)
		label := publicWindowLabel(firstText(text(value(limit, "limit_name", "limitName")), text(value(limit, "metered_feature", "meteredFeature"))), fallback)
		prefix := stableID(label, "additional") + "-"
		data.windows = appendCodexWindows(data.windows, nested(limit, "rate_limit", "rateLimit"), now, prefix, label, "-"+strconv.Itoa(i))
	}
	return data
}

func appendCodexWindows(windows []quotaWindow, limit object, now time.Time, prefix, resourceLabel, suffix string) []quotaWindow {
	primary := nested(limit, "primary_window", "primaryWindow")
	secondary := nested(limit, "secondary_window", "secondaryWindow")
	seconds := func(w object) float64 {
		n, _ := number(value(w, "limit_window_seconds", "limitWindowSeconds"))
		return n
	}

	both := []object{primary, secondary}
	short, long := -1, -1
	for i, raw := range both {
		span := seconds(raw)
		switch {
		case span == 5*3600 && short == -1:
			short = i
		case (span == 7*24*3600 || codexMonthly(span)) && long == -1:
			long = i
		}
	}
	if short == -1 && primary != nil && long != 0 {
		short = 0
	}
	if long == -1 && secondary != nil && short != 1 {
		long = 1
	}

	reached, _ := flag(value(limit, "limit_reached", "limitReached"))
	allowed, known := flag(limit["allowed"])
	limited := reached || (known && !allowed)
	firstWindow := len(windows)
	for _, entry := range []struct {
		index        int
		id, label    string
		defaultHours float64
	}{
		{short, "5h", "5h", 5},
		{long, "weekly", "Weekly", 168},
	} {
		if entry.index < 0 {
			continue
		}
		raw := both[entry.index]
		hours := seconds(raw) / 3600
		if hours <= 0 {
			hours = entry.defaultHours
		}
		if codexMonthly(seconds(raw)) {
			entry.id, entry.label = "monthly", "Monthly"
		}
		reset := absoluteTime(raw["reset_at"], raw["resetAt"])
		if reset == nil {
			reset = offsetTime(value(raw, "reset_after_seconds", "resetAfterSeconds"), now)
		}
		used, found := number(value(raw, "used_percent", "usedPercent"))
		if !found {
			if !limited || reset == nil {
				continue
			}
			used = 100
		}
		label := entry.label
		if resourceLabel != "" {
			label = resourceLabel + " " + label
		}
		windows = append(windows, quotaWindow{
			ID: prefix + entry.id + suffix, Label: label, Remaining: fraction(1 - used/100), ResetAt: reset,
			periodHours: hours, scoped: prefix != "",
		})
	}
	if limited {
		var firstReset *quotaWindow
		for i := firstWindow; i < len(windows); i++ {
			window := &windows[i]
			if future(window.ResetAt, now) == nil {
				continue
			}
			if window.Remaining == 0 {
				return windows
			}
			if firstReset == nil || window.ResetAt.Before(*firstReset.ResetAt) {
				firstReset = window
			}
		}
		// An explicit group-wide limit sometimes omits which window is blocking.
		if firstReset != nil {
			firstReset.limited = true
		}
	}
	return windows
}

func codexMonthly(seconds float64) bool {
	return seconds >= 28*24*3600 && seconds <= 31*24*3600
}

func parseClaude(payload object, _ time.Time) quotaData {
	var data quotaData
	var fable object
	for _, item := range array(payload, "limits") {
		limit, _ := item.(map[string]any)
		model := subobject(subobject(limit, "scope"), "model")
		name := strings.ToLower(text(model["display_name"]))
		if !strings.EqualFold(text(limit["kind"]), "weekly_scoped") || (name != "fable" && name != "fable 5") {
			continue
		}
		if _, ok := number(limit["percent"]); !ok {
			continue
		}
		if active, _ := flag(limit["is_active"]); active {
			fable = limit
			break
		}
		if fable == nil {
			fable = limit
		}
	}
	for _, spec := range []struct {
		key, id, label string
		hours          float64
		scoped         bool
	}{
		{"five_hour", "5h", "5h", 5, false},
		{"seven_day", "weekly", "Weekly", 168, false},
		{"seven_day_oauth_apps", "seven-day-oauth-apps", "Weekly OAuth apps", 168, true},
		{"seven_day_opus", "seven-day-opus", "Weekly Opus", 168, true},
		{"seven_day_sonnet", "seven-day-sonnet", "Weekly Sonnet", 168, true},
		{"seven_day_cowork", "seven-day-cowork", "Weekly Cowork", 168, true},
		{"iguana_necktie", "seven-day-fable", "Weekly Fable", 168, true},
	} {
		raw := subobject(payload, spec.key)
		used, found := number(raw["utilization"])
		if spec.key == "iguana_necktie" {
			_, hasLimit := number(raw["limit_dollars"])
			_, hasUsed := number(raw["used_dollars"])
			_, hasRemaining := number(raw["remaining_dollars"])
			switch {
			case hasLimit && (hasUsed || hasRemaining):
				// A full dollar balance is separate from the plan quota.
				continue
			case hasLimit || hasUsed || hasRemaining:
				spec.id, spec.label, spec.hours = "cloud-session-credits", "Cloud session credits", 0
			case fable != nil:
				continue
			}
		}
		if found {
			data.windows = append(data.windows, quotaWindow{
				ID: spec.id, Label: spec.label, Remaining: fraction(1 - used/100),
				ResetAt: absoluteTime(raw["resets_at"]), periodHours: spec.hours, scoped: spec.scoped,
			})
		}
	}
	if fable != nil {
		used, _ := number(fable["percent"])
		data.windows = append(data.windows, quotaWindow{
			ID: "seven-day-fable", Label: "Weekly Fable", Remaining: fraction(1 - used/100),
			ResetAt: absoluteTime(fable["resets_at"]), periodHours: 168, scoped: true,
		})
	}
	return data
}

func parseAntigravity(payload object) []quotaWindow {
	payload = unwrapBody(payload)
	var windows []quotaWindow
	seen := make(map[string]bool)
	for i, item := range array(payload, "groups") {
		group, _ := item.(map[string]any)
		groupFallback := fmt.Sprintf("Quota group %d", i+1)
		groupLabel := publicWindowLabel(text(value(group, "displayName", "display_name")), groupFallback)
		for j, item := range array(group, "buckets") {
			raw, _ := item.(map[string]any)
			remainingRaw := value(raw, "remainingFraction", "remaining_fraction")
			remaining, ok := number(remainingRaw)
			if trailing, found := strings.CutSuffix(text(remainingRaw), "%"); !ok && found {
				remaining, ok = number(trailing)
				remaining /= 100
			}
			if !ok {
				continue
			}
			period := strings.ToLower(text(raw["window"]))
			var hours float64
			switch period {
			case "5h", "five-hour", "five_hour":
				hours = 5
			case "weekly", "week":
				hours = 168
			}
			fallback := fmt.Sprintf("%s-%s-%d", stableID(groupLabel, "quota-group"), stableID(period, "bucket"), j+1)
			id := stableID(publicWindowLabel(text(value(raw, "bucketId", "bucket_id")), ""), fallback)
			if seen[id] {
				continue
			}
			seen[id] = true
			label := publicWindowLabel(firstText(text(value(raw, "displayName", "display_name")), text(raw["description"])), groupLabel)
			if label == groupLabel && period != "" {
				label += " " + publicWindowLabel(period, "quota")
			}
			windows = append(windows, quotaWindow{
				ID: id, Label: label, Remaining: fraction(remaining), periodHours: hours,
				ResetAt: absoluteTime(raw["resetTime"], raw["reset_time"]),
			})
		}
	}
	return windows
}

func parseKimi(payload object, now time.Time) quotaData {
	var data quotaData
	for i, item := range array(payload, "limits") {
		limit, _ := item.(map[string]any)
		detail := subobject(limit, "detail")
		if detail == nil {
			detail = limit
		}
		window := subobject(limit, "window")
		label := ""
		for _, key := range []string{"name", "title", "scope"} {
			label = firstText(label, text(value(limit, key)), text(value(detail, key)))
		}
		label = firstText(text(detail["name"]), text(detail["title"]), label)
		hours, durationLabel := kimiPeriod(window, limit, detail, label)
		label = publicWindowLabel(label, firstText(durationLabel, fmt.Sprintf("Limit %d", i+1)))
		data.windows = appendKimiWindow(data.windows, detail, now, "limit-"+strconv.Itoa(i), label, hours)
	}
	data.windows = appendKimiWindow(data.windows, subobject(payload, "usage"), now, "weekly", "Weekly", 168)
	monthly := subobject(subobject(payload, "usages"), "limit_month_total")
	if ratio, ok := number(monthly["used_ratio"]); ok {
		data.windows = append(data.windows, quotaWindow{
			ID: "monthly", Label: "Monthly", Remaining: fraction(1 - math.Round(ratio*100)/100),
			ResetAt: absoluteTime(monthly["reset_time"]), periodHours: 720,
		})
	}
	return data
}

func appendKimiWindow(windows []quotaWindow, raw object, now time.Time, id, label string, hours float64) []quotaWindow {
	limit, hasLimit := number(raw["limit"])
	if !hasLimit || math.Floor(limit) <= 0 {
		return windows
	}
	limit = math.Floor(limit)
	used, hasUsed := number(raw["used"])
	if !hasUsed {
		remaining, hasRemaining := number(raw["remaining"])
		if hasRemaining {
			used = limit - math.Floor(remaining)
		}
	}
	reset := absoluteTime(raw["reset_at"], raw["resetAt"], raw["reset_time"], raw["resetTime"])
	if reset == nil {
		for _, key := range []string{"reset_in", "resetIn", "ttl"} {
			if reset = offsetTime(raw[key], now); reset != nil {
				break
			}
		}
	}
	return append(windows, quotaWindow{
		ID: id, Label: label, Remaining: fraction(1 - math.Floor(used)/limit), ResetAt: reset, periodHours: hours,
	})
}

func kimiPeriod(window, item, detail object, label string) (float64, string) {
	var duration float64
	for _, raw := range []object{window, item, detail} {
		if n, ok := number(raw["duration"]); ok {
			duration = math.Floor(n)
			break
		}
	}
	if duration > 0 {
		unit := strings.TrimPrefix(strings.ToUpper(firstText(text(window["timeUnit"]), text(item["timeUnit"]), text(detail["timeUnit"]))), "TIME_UNIT_")
		switch strings.TrimSuffix(unit, "S") {
		case "SECOND":
			return duration / 3600, fmt.Sprintf("%gs", duration)
		case "HOUR":
			return duration, fmt.Sprintf("%gh", duration)
		case "DAY":
			return duration * 24, fmt.Sprintf("%gd", duration)
		case "WEEK":
			return duration * 168, fmt.Sprintf("%gw", duration)
		default:
			if math.Mod(duration, 60) == 0 {
				return duration / 60, fmt.Sprintf("%gh", duration/60)
			}
			return duration / 60, fmt.Sprintf("%gm", duration)
		}
	}
	label = strings.ToLower(label)
	switch {
	case strings.Contains(label, "day") || strings.Contains(label, "daily"):
		return 24, ""
	case strings.Contains(label, "week"):
		return 168, ""
	case strings.Contains(label, "month"):
		return 720, ""
	case strings.Contains(label, "5h") || strings.Contains(label, "hour"):
		return 5, ""
	default:
		return 0, ""
	}
}

func publicWindowLabel(raw, fallback string) string {
	if safeLabel.MatchString(raw) && !secretLike.MatchString(raw) && !longIdentifier.MatchString(raw) {
		return raw
	}
	return fallback
}
