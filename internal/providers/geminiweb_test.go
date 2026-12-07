package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Real page shape, minimised: the usage page embeds a Relay preload blob
// whose response JSON (itself a JSON string) carries getUsageInfo with the
// two GXU buckets. Percentages and credit counts are the observed Ultra
// values; the 5-hour bucket is given a non-zero use so the remaining math
// is exercised.
const geminiUsageFixture = `<!DOCTYPE html><html><head>
<script type="application/json" data-bg3-relay-preload>
[["UsagePageQuery",{"variables":{}},"{\"data\":{\"getUsageInfo\":{\"subscriptionTier\":\"TIER2\",\"buckets\":[{\"type\":\"GXU_FIVE_HOURLY\",\"percentageUsed\":12.5,\"remainingCredits\":\"48000\",\"resetTime\":\"2026-12-07T14:21:00Z\"},{\"type\":\"GXU_WEEKLY\",\"percentageUsed\":30,\"remainingCredits\":\"967680\",\"resetTime\":\"2026-12-13T14:21:00Z\"}]}}}"]]
</script>
</head><body><div>Usage limits</div></body></html>`

func TestParseGeminiUsagePage(t *testing.T) {
	usage, err := parseGeminiUsagePage([]byte(geminiUsageFixture))
	if err != nil {
		t.Fatal(err)
	}
	if usage.Tier != "TIER2" {
		t.Fatalf("tier = %q", usage.Tier)
	}
	if got := usage.FiveHour.RemainingPct(); got != 87.5 {
		t.Fatalf("5-hour remaining = %v, want 87.5", got)
	}
	if got := usage.Weekly.RemainingPct(); got != 70 {
		t.Fatalf("weekly remaining = %v, want 70", got)
	}
	if usage.FiveHour.RemainingCredits != "48000" {
		t.Fatalf("5-hour credits = %q", usage.FiveHour.RemainingCredits)
	}
	if usage.Weekly.RemainingCredits != "967680" {
		t.Fatalf("weekly credits = %q", usage.Weekly.RemainingCredits)
	}
	wantFive := time.Date(2026, 12, 7, 14, 21, 0, 0, time.UTC)
	if usage.FiveHour.ResetAt == nil || !usage.FiveHour.ResetAt.Equal(wantFive) {
		t.Fatalf("5-hour reset = %v, want %v", usage.FiveHour.ResetAt, wantFive)
	}
	wantWeek := time.Date(2026, 12, 13, 14, 21, 0, 0, time.UTC)
	if usage.Weekly.ResetAt == nil || !usage.Weekly.ResetAt.Equal(wantWeek) {
		t.Fatalf("weekly reset = %v, want %v", usage.Weekly.ResetAt, wantWeek)
	}
}

// The same payload as a plain inline object (no preload wrapper) must parse
// too, so a frontend reshuffle that drops the wrapper does not break reads.
func TestParseGeminiUsagePageInlineObject(t *testing.T) {
	page := `<html><body><script>window.__data = {"getUsageInfo":{"subscriptionTier":"TIER2","usageBuckets":{"GXU_FIVE_HOURLY":{"percentageUsed":0,"remainingCredits":"48000","resetTime":"2026-12-07T14:21:00Z"},"GXU_WEEKLY":{"percentageUsed":100,"remainingCredits":"0","resetTime":"2026-12-13T14:21:00Z"}}}};</script></body></html>`
	usage, err := parseGeminiUsagePage([]byte(page))
	if err != nil {
		t.Fatal(err)
	}
	if got := usage.FiveHour.RemainingPct(); got != 100 {
		t.Fatalf("5-hour remaining = %v, want 100", got)
	}
	if got := usage.Weekly.RemainingPct(); got != 0 {
		t.Fatalf("weekly remaining = %v, want 0", got)
	}
}

func TestParseGeminiUsagePageMissingData(t *testing.T) {
	if _, err := parseGeminiUsagePage([]byte(`<html><body>sign in</body></html>`)); err == nil {
		t.Fatal("expected an error when getUsageInfo is absent")
	}
	oneBucket := `{"getUsageInfo":{"subscriptionTier":"TIER2","buckets":[{"type":"GXU_FIVE_HOURLY","percentageUsed":1,"remainingCredits":"1","resetTime":"2026-12-07T14:21:00Z"}]}}`
	if _, err := parseGeminiUsagePage([]byte(oneBucket)); err == nil {
		t.Fatal("expected an error when the weekly bucket is missing")
	}
}

// relayPreloadBlock renders one data-bg3-relay-preload script block the way
// the real page does: a JSON object whose events carry chunk strings.
func relayPreloadBlock(t *testing.T, chunks ...string) string {
	t.Helper()
	events := make([]any, 0, len(chunks)+1)
	for _, c := range chunks {
		events = append(events, map[string]any{"id": "usage:0", "kind": "chunk", "chunk": c})
	}
	events = append(events, map[string]any{"id": "usage:0", "kind": "complete"})
	raw, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		t.Fatal(err)
	}
	return `<script type="application/json" data-bg3-relay-preload nonce="test">` + string(raw) + `</script>`
}

// The streamed Relay shape a real Ultra account's usage page serves: the
// preload chunks are fragments of one JSON array (the first opens it, the
// last is the closing "]"), the buckets sit in a pools array keyed by
// poolType with reset times under gxu.windowRefreshesAt, and a second,
// incomplete getUsageInfo (pools without percentageUsed or gxu) rides along
// under if_extra_usage_enabled and must not win.
func relayStreamUsageFixture(t *testing.T) string {
	t.Helper()
	complete := `{"subscriptionTier":"TIER2","pools":[` +
		`{"poolType":"GXU_FIVE_HOURLY","percentageUsed":0.0,"remainingCredits":"48000","gxu":{"windowRefreshesAt":"2026-12-07T19:21:52.907888Z"}},` +
		`{"poolType":"GXU_WEEKLY","percentageUsed":0.0,"remainingCredits":"967680","gxu":{"windowRefreshesAt":"2026-12-13T14:21:52.907950Z"}}` +
		`],"useOverageAiCredits":false,"advancedSettings":null}`
	incomplete := `{"useOverageAiCredits":false,"advancedSettings":null,"pools":[` +
		`{"poolType":"GXU_FIVE_HOURLY","remainingCredits":"48000"},` +
		`{"poolType":"GXU_WEEKLY","remainingCredits":"967680"}]}`
	first := `[{"data":{"viewer":{"if_can_see_usage_limits":{` +
		`"rpcs":{"getUsageInfo":` + complete + `,"id":"ViewerRpcs__viewer_rpcs_v1"},` +
		`"if_extra_usage_enabled":{"__typename":"Viewer","rpcs":{"getUsageInfo":` + incomplete + `,"id":"ViewerRpcs__viewer_rpcs_v1"}}` +
		`}}},"path":[]}`
	second := `,{"data":{"__typename":"ViewerRpcs","getG1Interventions":{"interventionEntries":[]}},"path":["viewer","__defer__:0"]}`
	return `<!DOCTYPE html><html><head>` +
		`<script type="application/json" data-bg3-relay-preload nonce="test">{"expected":[{"id":"usage:0","querySignature":"x"}]}</script>` +
		relayPreloadBlock(t, first) +
		relayPreloadBlock(t, second, "]") +
		`</head><body><div>Usage limits</div></body></html>`
}

func checkRelayStreamUsage(t *testing.T, usage geminiUsage) {
	t.Helper()
	if usage.Tier != "TIER2" {
		t.Fatalf("tier = %q, want TIER2", usage.Tier)
	}
	if usage.FiveHour.PercentageUsed != 0 {
		t.Fatalf("5-hour percentageUsed = %v, want 0", usage.FiveHour.PercentageUsed)
	}
	if got := usage.FiveHour.RemainingPct(); got != 100 {
		t.Fatalf("5-hour remaining = %v, want 100", got)
	}
	if usage.FiveHour.RemainingCredits != "48000" {
		t.Fatalf("5-hour credits = %q, want 48000", usage.FiveHour.RemainingCredits)
	}
	wantFive := time.Date(2026, 12, 7, 19, 21, 52, 907888000, time.UTC)
	if usage.FiveHour.ResetAt == nil || !usage.FiveHour.ResetAt.Equal(wantFive) {
		t.Fatalf("5-hour reset = %v, want %v", usage.FiveHour.ResetAt, wantFive)
	}
	if usage.Weekly.PercentageUsed != 0 {
		t.Fatalf("weekly percentageUsed = %v, want 0", usage.Weekly.PercentageUsed)
	}
	if got := usage.Weekly.RemainingPct(); got != 100 {
		t.Fatalf("weekly remaining = %v, want 100", got)
	}
	if usage.Weekly.RemainingCredits != "967680" {
		t.Fatalf("weekly credits = %q, want 967680", usage.Weekly.RemainingCredits)
	}
	wantWeek := time.Date(2026, 12, 13, 14, 21, 52, 907950000, time.UTC)
	if usage.Weekly.ResetAt == nil || !usage.Weekly.ResetAt.Equal(wantWeek) {
		t.Fatalf("weekly reset = %v, want %v", usage.Weekly.ResetAt, wantWeek)
	}
}

func TestParseGeminiUsagePageRelayStream(t *testing.T) {
	usage, err := parseGeminiUsagePage([]byte(relayStreamUsageFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	checkRelayStreamUsage(t, usage)
}

// The full captured page from a real account, when present, must parse end
// to end; this is the regression test for the layout that defeated the
// previous parser.
func TestParseGeminiUsagePageRealSample(t *testing.T) {
	raw, err := os.ReadFile("/tmp/geminiweb-dump.html")
	if err != nil {
		if os.IsNotExist(err) {
			t.Skip("real usage page sample not present")
		}
		t.Fatal(err)
	}
	usage, err := parseGeminiUsagePage(raw)
	if err != nil {
		t.Fatal(err)
	}
	checkRelayStreamUsage(t, usage)
}

func TestGeminiWebUnconfiguredWithoutCookie(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)
	_ = d.Store.Set(ctx, "browser_cookies", "off")

	_, err := GeminiWeb{}.Collect(ctx, d)
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestGeminiWebCollect(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "SID=abc") {
			http.Error(w, "no session", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(geminiUsageFixture))
	}))
	defer srv.Close()

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gemini_web_endpoint", srv.URL)
	_ = d.Store.Set(ctx, "gemini_cookie", "SID=abc; SAPISID=xyz")

	snaps, err := GeminiWeb{}.Collect(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 {
		t.Fatalf("snapshots = %d, want 1", len(snaps))
	}
	sn := snaps[0]
	if sn.Provider != "gemini-web" || sn.Metric != "gemini_web" || sn.Label != "Gemini Web" {
		t.Fatalf("snapshot identity = %q/%q/%q", sn.Provider, sn.Metric, sn.Label)
	}
	if sn.Total != 100 || sn.Unit != "%" {
		t.Fatalf("snapshot scale = %v %q", sn.Total, sn.Unit)
	}
	if len(sn.Series) != 2 {
		t.Fatalf("series = %d, want 2", len(sn.Series))
	}
	if sn.Series[0].Label != "5-hour" || sn.Series[0].Remaining != 87.5 {
		t.Fatalf("5-hour series = %+v", sn.Series[0])
	}
	if sn.Series[1].Label != "weekly" || sn.Series[1].Remaining != 70 {
		t.Fatalf("weekly series = %+v", sn.Series[1])
	}
	// The card level follows the tightest window.
	if sn.Remaining != 70 {
		t.Fatalf("card remaining = %v, want 70", sn.Remaining)
	}
	if !strings.Contains(sn.Note, "48000") || !strings.Contains(sn.Note, "967680") || !strings.Contains(sn.Note, "TIER2") {
		t.Fatalf("note lost credits or tier: %q", sn.Note)
	}
}

// A page that no longer parses must leave its raw body in the dump file so
// the real layout can be inspected, and the error must carry the status and
// body size as first diagnostic clues.
func TestGeminiWebDumpsFailedResponse(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)

	dump := filepath.Join(t.TempDir(), "geminiweb-last-response.html")
	origPath := geminiWebDumpPath
	geminiWebDumpPath = func() string { return dump }
	t.Cleanup(func() { geminiWebDumpPath = origPath })

	body := `<html><body><div>Usage limits moved</div></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gemini_web_endpoint", srv.URL)
	_ = d.Store.Set(ctx, "gemini_cookie", "SID=abc; SAPISID=xyz")

	_, err := GeminiWeb{}.Collect(ctx, d)
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if !strings.Contains(err.Error(), "status 200") || !strings.Contains(err.Error(), fmt.Sprintf("%d bytes", len(body))) {
		t.Fatalf("err = %v, want status and byte count", err)
	}
	raw, rerr := os.ReadFile(dump)
	if rerr != nil {
		t.Fatalf("dump file not written: %v", rerr)
	}
	if string(raw) != body {
		t.Fatalf("dump = %q, want the raw response body", raw)
	}
	info, serr := os.Stat(dump)
	if serr != nil {
		t.Fatal(serr)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("dump perm = %o, want 600", perm)
	}
}

func TestGeminiWebPausesOnExpiredAuth(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gemini_web_endpoint", srv.URL)
	_ = d.Store.Set(ctx, "gemini_cookie", "SID=abc; SAPISID=old")

	if _, err := (GeminiWeb{}).Collect(ctx, d); !errors.Is(err, ErrExpiredAuth) {
		t.Fatalf("first collect err = %v, want ErrExpiredAuth", err)
	}
	if _, err := (GeminiWeb{}).Collect(ctx, d); !errors.Is(err, ErrExpiredAuth) {
		t.Fatalf("second collect err = %v, want ErrExpiredAuth", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (paused session must not re-probe)", got)
	}
}
