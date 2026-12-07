package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abcdlsj/gauge/internal/model"
)

// GeminiWeb reads the Gemini web app's own quota pools from
// gemini.google.com/usage. The web app meters separately from Antigravity:
// its usage page embeds a Relay preload payload whose getUsageInfo carries
// two buckets (GXU_FIVE_HOURLY and GXU_WEEKLY), each with a used percentage,
// a remaining credit count and an exact reset time. The page answers a plain
// GET with the session cookie, so the collector reuses the same cookie
// sources as Flow and Colab and needs no API key or SAPISID hash.
type GeminiWeb struct{}

const defaultGeminiWebEndpoint = "https://gemini.google.com/usage"

func (GeminiWeb) Name() string            { return "gemini-web" }
func (GeminiWeb) Title() string           { return "Gemini Web" }
func (GeminiWeb) Interval() time.Duration { return 30 * time.Minute }

// Collect fetches the usage page and turns its two buckets into one card
// with a series per window, mirroring the Antigravity family cards.
func (GeminiWeb) Collect(ctx context.Context, d *Deps) ([]model.Snapshot, error) {
	endpoint := d.SettingDefault(ctx, "gemini_web_endpoint", defaultGeminiWebEndpoint)
	cookie := geminiCookie(ctx, d)
	if cookie == "" {
		return nil, fmt.Errorf("%w: no cookie; enable browser cookies or paste gemini_cookie", ErrNotConfigured)
	}

	// A rejected session pauses automatic polling until a new cookie appears;
	// manual refreshes probe upstream once so the user can test recovery now.
	if !isManualRefresh(ctx) && d.Setting(ctx, "gemini_auth_state") == "expired" {
		if d.Setting(ctx, "gemini_cookie_fp") == shortFingerprint(cookie) {
			if d.UsesBrowserCookies(ctx) {
				return nil, fmt.Errorf("%w: waiting for Chrome to refresh Google session", ErrExpiredAuth)
			}
			return nil, fmt.Errorf("%w: session paused, update the cookie", ErrExpiredAuth)
		}
		_ = d.Store.Delete(ctx, "gemini_auth_state")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0 Safari/537.36")

	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := readLimited(resp.Body, 16<<20)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if d.Setting(ctx, "gemini_auth_state") != "" {
			_ = d.Store.Delete(ctx, "gemini_auth_state")
			_ = d.Store.Delete(ctx, "gemini_cookie_fp")
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		_ = d.Store.Set(ctx, "gemini_auth_state", "expired")
		_ = d.Store.Set(ctx, "gemini_cookie_fp", shortFingerprint(cookie))
		if d.UsesBrowserCookies(ctx) {
			return nil, fmt.Errorf("%w: waiting for Chrome to refresh Google session (HTTP %d)", ErrExpiredAuth, resp.StatusCode)
		}
		return nil, fmt.Errorf("%w: HTTP %d: %s", ErrExpiredAuth, resp.StatusCode, snippet(body))
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: HTTP 429: %s", ErrRateLimited, snippet(body))
	default:
		return nil, fmt.Errorf("gemini-web: HTTP %d: %s", resp.StatusCode, snippet(body))
	}

	usage, err := parseGeminiUsagePage(body)
	if err != nil {
		// Keep the raw page so a layout change can be diagnosed from the
		// actual response instead of guessed at from the error alone.
		dumpGeminiWebResponse(d, body)
		return nil, fmt.Errorf("%w: status %d, %d bytes", err, resp.StatusCode, len(body))
	}

	series := []model.Series{
		{Label: "5-hour", Remaining: usage.FiveHour.RemainingPct(), Total: 100, Unit: "%", ResetAt: usage.FiveHour.ResetAt},
		{Label: "weekly", Remaining: usage.Weekly.RemainingPct(), Total: 100, Unit: "%", ResetAt: usage.Weekly.ResetAt},
	}
	lowest := series[0]
	if series[1].Remaining < lowest.Remaining {
		lowest = series[1]
	}

	note := ""
	if usage.Tier != "" {
		note = "Tier " + geminiTierLabel(usage.Tier)
	}
	var credits []string
	if usage.FiveHour.RemainingCredits != "" {
		credits = append(credits, "5-hour credits "+usage.FiveHour.RemainingCredits)
	}
	if usage.Weekly.RemainingCredits != "" {
		credits = append(credits, "weekly credits "+usage.Weekly.RemainingCredits)
	}
	if len(credits) > 0 {
		if note != "" {
			note += " · "
		}
		note += strings.Join(credits, " · ")
	}

	out := []model.Snapshot{{
		Provider:  "gemini-web",
		Metric:    "gemini_web",
		Label:     "Gemini Web",
		Remaining: lowest.Remaining,
		Total:     100,
		Unit:      "%",
		Note:      note,
		ResetAt:   lowest.ResetAt,
		Status:    statusFor(lowest.Remaining),
		Series:    series,
		UpdatedAt: time.Now().UTC(),
	}}
	d.tagSession(ctx, "gemini-web", cookie, out)
	return out, nil
}

// geminiWebDumpFileName is where the body of a usage page that failed to
// parse is kept, so the real response can be inspected when Google moves
// the layout again.
const geminiWebDumpFileName = "geminiweb-last-response.html"

// geminiWebDumpPath resolves the dump location: the Gauge data directory
// (the same os.UserConfigDir()/Gauge the app keeps quota.db in), falling
// back to the temp dir when no config dir is available. A var so tests can
// redirect it.
var geminiWebDumpPath = func() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "Gauge", geminiWebDumpFileName)
	}
	return filepath.Join(os.TempDir(), geminiWebDumpFileName)
}

// dumpGeminiWebResponse writes a failed response body to the dump file
// (0600, overwritten). A dump failure is only logged; it never masks the
// parse error that triggered it.
func dumpGeminiWebResponse(d *Deps, body []byte) {
	path := geminiWebDumpPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		if d != nil && d.Log != nil {
			d.Log.Printf("gemini-web: prepare dump dir for %s: %v", path, err)
		}
		return
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		if d != nil && d.Log != nil {
			d.Log.Printf("gemini-web: dump failed response to %s: %v", path, err)
		}
	}
}

// HasFreshCredentials reports whether a paused Gemini Web session now sees a
// new cookie (for example after Chrome rotated Google's session cookies).
func (GeminiWeb) HasFreshCredentials(ctx context.Context, d *Deps) bool {
	if d.Setting(ctx, "gemini_auth_state") != "expired" {
		return false
	}
	cookie := geminiCookie(ctx, d)
	return cookie != "" && d.Setting(ctx, "gemini_cookie_fp") != shortFingerprint(cookie)
}

// geminiCookie prefers the live browser session over a pasted cookie.
func geminiCookie(ctx context.Context, d *Deps) string {
	if header, ok := d.BrowserCookies(ctx, "gemini.google.com", googleCookieNames); ok {
		return header
	}
	return d.Setting(ctx, "gemini_cookie")
}

// geminiTierLabel annotates the raw subscriptionTier id. Only the id a real
// Ultra account was observed to report is translated; anything else stays raw.
func geminiTierLabel(id string) string {
	if id == "TIER2" {
		return "TIER2 (Ultra)"
	}
	return id
}

// geminiUsage is the decoded getUsageInfo payload of the usage page.
type geminiUsage struct {
	Tier     string
	FiveHour geminiBucket
	Weekly   geminiBucket
}

// geminiBucket is one GXU_* window of the web app's quota.
type geminiBucket struct {
	PercentageUsed   float64
	RemainingCredits string
	ResetAt          *time.Time
}

// RemainingPct converts the bucket's used percentage into what is left.
func (b geminiBucket) RemainingPct() float64 {
	left := 100 - b.PercentageUsed
	if left < 0 {
		return 0
	}
	if left > 100 {
		return 100
	}
	return left
}

// parseGeminiUsagePage extracts getUsageInfo from the usage page HTML. The
// page embeds it in the Relay preload stream (see
// usageInfoFromRelayPreload); older extraction strategies stay as fallbacks
// in case the frontend reshuffles how the payload is delivered. Every path
// fails with a plain error (never a panic) when the layout has moved.
func parseGeminiUsagePage(body []byte) (geminiUsage, error) {
	text := string(body)
	info := usageInfoFromRelayPreload(text)
	if info == nil {
		info = findUsageInfoInText(text)
	}
	if info == nil && strings.Contains(text, `\"`) {
		// The preload may sit inside another JSON string, with its quotes
		// escaped; retry on the unescaped text.
		unescaped := strings.ReplaceAll(text, `\"`, `"`)
		info = usageInfoFromRelayPreload(unescaped)
		if info == nil {
			info = findUsageInfoInText(unescaped)
		}
	}
	if info == nil {
		return geminiUsage{}, fmt.Errorf("gemini-web: getUsageInfo not found in usage page (signed out or layout changed)")
	}

	out := geminiUsage{}
	if tier, ok := info["subscriptionTier"].(string); ok {
		out.Tier = tier
	}
	buckets := map[string]*geminiBucket{}
	collectGeminiBuckets(info, buckets, 0)
	five, okFive := buckets["GXU_FIVE_HOURLY"]
	week, okWeek := buckets["GXU_WEEKLY"]
	if !okFive || !okWeek {
		return geminiUsage{}, fmt.Errorf("gemini-web: usage buckets incomplete (5-hour found: %v, weekly found: %v)", okFive, okWeek)
	}
	out.FiveHour = *five
	out.Weekly = *week
	return out, nil
}

// usageInfoFromRelayPreload decodes the page's Relay preload stream and
// returns its getUsageInfo object. Each data-bg3-relay-preload block is JSON
// ({"events":[{"kind":"chunk","chunk":"..."}, ...]}) and the chunk strings
// are fragments of a single streamed JSON array: the first opens the array,
// each later one adds an element (hence the leading comma on most of them)
// and the last closes it, so the primary decode joins them back together.
// Each chunk is also tried on its own, leading comma dropped, in case the
// framing changes. The page carries more than one getUsageInfo — the
// extra-usage variant's pools omit percentageUsed and the reset times — so
// a candidate whose pools report percentageUsed wins over an incomplete
// one. The winning object's buckets live in its pools array, keyed by
// poolType, with reset times under each pool's gxu.windowRefreshesAt.
func usageInfoFromRelayPreload(text string) map[string]any {
	chunks := relayPreloadChunks(text)
	if len(chunks) == 0 {
		return nil
	}
	var candidates []map[string]any
	if joined := strings.Join(chunks, ""); strings.Contains(joined, "getUsageInfo") {
		var v any
		if json.Unmarshal([]byte(joined), &v) == nil {
			collectUsageInfoCandidates(v, &candidates, 0)
		}
	}
	for _, chunk := range chunks {
		s := strings.TrimPrefix(chunk, ",")
		if !strings.Contains(s, "getUsageInfo") {
			continue
		}
		var v any
		if json.Unmarshal([]byte(s), &v) == nil {
			collectUsageInfoCandidates(v, &candidates, 0)
		}
	}
	for _, info := range candidates {
		if usageInfoComplete(info) {
			return info
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return nil
}

// relayPreloadChunks returns the chunk strings of every
// data-bg3-relay-preload block on the page, in document order. Blocks
// without events (the "expected" manifest) contribute nothing.
func relayPreloadChunks(text string) []string {
	var chunks []string
	rest := text
	for {
		idx := strings.Index(rest, "data-bg3-relay-preload")
		if idx < 0 {
			return chunks
		}
		rest = rest[idx+len("data-bg3-relay-preload"):]
		gt := strings.IndexByte(rest, '>')
		if gt < 0 {
			return chunks
		}
		rest = rest[gt+1:]
		end := strings.Index(rest, "</script>")
		if end < 0 {
			return chunks
		}
		block := rest[:end]
		rest = rest[end+len("</script>"):]
		var payload struct {
			Events []struct {
				Chunk string `json:"chunk"`
			} `json:"events"`
		}
		if json.Unmarshal([]byte(block), &payload) != nil {
			continue
		}
		for _, ev := range payload.Events {
			if ev.Chunk != "" {
				chunks = append(chunks, ev.Chunk)
			}
		}
	}
}

// usageInfoComplete reports whether the candidate's pools carry real
// readings: the extra-usage getUsageInfo lists pools with remainingCredits
// only, so a pool with percentageUsed marks the full usage payload.
func usageInfoComplete(info map[string]any) bool {
	pools, ok := info["pools"].([]any)
	if !ok {
		return false
	}
	for _, raw := range pools {
		if pm, ok := raw.(map[string]any); ok {
			if _, ok := pm["percentageUsed"]; ok {
				return true
			}
		}
	}
	return false
}

// collectUsageInfoCandidates appends every getUsageInfo object found in a
// decoded JSON value, descending into strings that are themselves JSON.
func collectUsageInfoCandidates(v any, out *[]map[string]any, depth int) {
	if depth > 16 {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		if raw, ok := t["getUsageInfo"]; ok {
			if info, ok := raw.(map[string]any); ok {
				*out = append(*out, info)
			}
		}
		for _, val := range t {
			collectUsageInfoCandidates(val, out, depth+1)
		}
	case []any:
		for _, val := range t {
			collectUsageInfoCandidates(val, out, depth+1)
		}
	case string:
		if strings.Contains(t, "getUsageInfo") {
			var inner any
			if json.Unmarshal([]byte(t), &inner) == nil {
				collectUsageInfoCandidates(inner, out, depth+1)
			}
		}
	}
}

// findUsageInfoInText locates the getUsageInfo object in page text: first via
// the data-bg3-relay-preload payload, then via the JSON object that encloses
// the first getUsageInfo mention.
func findUsageInfoInText(text string) map[string]any {
	if !strings.Contains(text, "getUsageInfo") {
		return nil
	}
	if idx := strings.Index(text, "data-bg3-relay-preload"); idx >= 0 {
		rest := text[idx:]
		if start := strings.IndexAny(rest, "{["); start >= 0 {
			if payload, ok := scanBalancedJSON(rest, start); ok {
				var v any
				if json.Unmarshal([]byte(payload), &v) == nil {
					if info, found := findUsageInfoValue(v, 0); found {
						return info
					}
				}
			}
		}
	}
	if info, ok := enclosingUsageInfo(text); ok {
		return info
	}
	return nil
}

// findUsageInfoValue walks a decoded JSON value (descending into strings
// that are themselves JSON) looking for an object with a getUsageInfo key.
func findUsageInfoValue(v any, depth int) (map[string]any, bool) {
	if depth > 12 {
		return nil, false
	}
	switch t := v.(type) {
	case map[string]any:
		if raw, ok := t["getUsageInfo"]; ok {
			if info, ok := raw.(map[string]any); ok {
				return info, true
			}
		}
		for _, val := range t {
			if info, ok := findUsageInfoValue(val, depth+1); ok {
				return info, true
			}
		}
	case []any:
		for _, val := range t {
			if info, ok := findUsageInfoValue(val, depth+1); ok {
				return info, true
			}
		}
	case string:
		if strings.Contains(t, "getUsageInfo") {
			var inner any
			if json.Unmarshal([]byte(t), &inner) == nil {
				return findUsageInfoValue(inner, depth+1)
			}
		}
	}
	return nil, false
}

// enclosingUsageInfo finds the JSON object that directly holds the first
// getUsageInfo key in raw text, by trying opening braces before the mention
// (nearest first) and keeping the first that parses and contains the key.
func enclosingUsageInfo(text string) (map[string]any, bool) {
	idx := strings.Index(text, "getUsageInfo")
	if idx < 0 {
		return nil, false
	}
	attempts := 0
	for i := idx - 1; i >= 0 && attempts < 128; i-- {
		if text[i] != '{' {
			continue
		}
		attempts++
		payload, ok := scanBalancedJSON(text, i)
		if !ok {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(payload), &m) != nil {
			continue
		}
		if raw, has := m["getUsageInfo"]; has {
			if info, ok := raw.(map[string]any); ok {
				return info, true
			}
			continue
		}
		// The object itself may be the usage info.
		if _, has := m["subscriptionTier"]; has && strings.Contains(payload, "GXU_") {
			return m, true
		}
	}
	return nil, false
}

// scanBalancedJSON returns the JSON value starting at s[start] (a '{' or
// '['), tracking string literals and escapes so braces inside strings do
// not unbalance the scan.
func scanBalancedJSON(s string, start int) (string, bool) {
	if start < 0 || start >= len(s) || (s[start] != '{' && s[start] != '[') {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// bucketIDs are the getUsageInfo bucket identifiers the web app reports.
var bucketIDs = []string{"GXU_FIVE_HOURLY", "GXU_WEEKLY"}

// collectGeminiBuckets walks the getUsageInfo value and records every object
// that names a bucket, either as a key ("GXU_WEEKLY": {...}) or through an
// identifier field ("poolType": "GXU_WEEKLY", ... in the pools array).
func collectGeminiBuckets(v any, out map[string]*geminiBucket, depth int) {
	if depth > 12 {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		for _, id := range bucketIDs {
			if raw, ok := t[id]; ok {
				if bm, ok := raw.(map[string]any); ok {
					if b, valid := parseGeminiBucket(bm); valid {
						out[id] = b
					}
				}
			}
		}
		if id := geminiBucketID(t); id != "" {
			if b, valid := parseGeminiBucket(t); valid {
				out[id] = b
			}
		}
		for _, val := range t {
			collectGeminiBuckets(val, out, depth+1)
		}
	case []any:
		for _, val := range t {
			collectGeminiBuckets(val, out, depth+1)
		}
	}
}

// geminiBucketID returns the bucket an object identifies itself as, if any.
// The web app's pools name themselves through poolType.
func geminiBucketID(m map[string]any) string {
	for _, key := range []string{"poolType", "type", "bucket", "bucketType", "name", "id", "window", "kind"} {
		if s, ok := m[key].(string); ok {
			for _, id := range bucketIDs {
				if s == id {
					return id
				}
			}
		}
	}
	return ""
}

// parseGeminiBucket decodes one bucket object. A bucket without a usable
// percentageUsed is not a bucket reading at all.
func parseGeminiBucket(m map[string]any) (*geminiBucket, bool) {
	pct, ok := geminiNumberField(m, "percentageUsed", "percentage_used", "usedPercentage", "percentUsed")
	if !ok {
		return nil, false
	}
	b := &geminiBucket{PercentageUsed: pct}
	if raw, ok := m["remainingCredits"]; ok {
		switch t := raw.(type) {
		case string:
			b.RemainingCredits = t
		case float64:
			b.RemainingCredits = strconv.FormatFloat(t, 'f', -1, 64)
		}
	}
	for _, key := range []string{"resetTime", "resetsAt", "resetAt", "resetTimestamp", "nextResetTime", "resetDate", "expiryTime", "expirationTime"} {
		if raw, ok := m[key]; ok {
			if ts := geminiTimeField(raw); ts != nil {
				b.ResetAt = ts
				break
			}
		}
	}
	if b.ResetAt == nil {
		// The web pools keep the reset time one level down, in the pool's
		// gxu object, not on the pool itself.
		if gxu, ok := m["gxu"].(map[string]any); ok {
			for _, key := range []string{"windowRefreshesAt", "windowResetsAt", "refreshesAt", "resetsAt"} {
				if raw, ok := gxu[key]; ok {
					if ts := geminiTimeField(raw); ts != nil {
						b.ResetAt = ts
						break
					}
				}
			}
		}
	}
	return b, true
}

// geminiNumberField reads the first of keys that holds a number (or a
// numeric string).
func geminiNumberField(m map[string]any, keys ...string) (float64, bool) {
	for _, key := range keys {
		raw, ok := m[key]
		if !ok {
			continue
		}
		switch t := raw.(type) {
		case float64:
			return t, true
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

// geminiTimeField parses a reset timestamp given as an RFC 3339 string, a
// unix seconds/milliseconds number or string, or a protobuf-style
// {"seconds": ..., "nanos": ...} object.
func geminiTimeField(raw any) *time.Time {
	switch t := raw.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z07:00"} {
			if ts, err := time.Parse(layout, s); err == nil {
				u := ts.UTC()
				return &u
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return geminiUnixTime(f)
		}
	case float64:
		return geminiUnixTime(t)
	case map[string]any:
		if sec, ok := geminiNumberField(t, "seconds", "sec"); ok {
			ts := time.Unix(int64(sec), 0).UTC()
			return &ts
		}
	}
	return nil
}

// geminiUnixTime interprets a bare number as unix seconds, or milliseconds
// when its magnitude demands it.
func geminiUnixTime(f float64) *time.Time {
	if math.Abs(f) > 1e12 {
		ts := time.UnixMilli(int64(f)).UTC()
		return &ts
	}
	ts := time.Unix(int64(f), 0).UTC()
	return &ts
}
