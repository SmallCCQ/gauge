package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/abcdlsj/gauge/internal/model"
)

// GCPCredits reads the Google Cloud promotional-credit ledger directly,
// the way the Cloud Console's Billing -> Credits page does: with the Google
// session cookie, through the clients6 billing endpoints. Unlike GCPBilling
// (the BigQuery export route) this needs no export table and no starting
// balance to subtract from — ListCredits returns every grant with its own
// granted amount, remaining amount and expiry, so monthly grants (such as
// the Developer Program credit) show up on their own.
type GCPCredits struct{}

const (
	gcpCreditsOrigin   = "https://console.cloud.google.com"
	defaultPantheonKey = "AIzaSyCI-zsRP85UVOi0DjtiCwWBwQ1djDy741g"

	defaultBillingAccountsEndpoint = "https://cloudbilling.clients6.google.com/v1/billingAccounts"
	defaultConsoleGraphQLBase      = "https://cloudconsole-pa.clients6.google.com"
	listCreditsPath                = "/v3/entityServices/BillingpricefactorsEntityService/schemas/BILLINGPRICEFACTORS_GRAPHQL:batchGraphql"
	freeTrialPath                  = "/v3/entityServices/FreetrialEntityService/schemas/FREETRIAL_GRAPHQL:batchGraphql"
)

// The GraphQL documents below are copied verbatim from the console frontend
// (via the Antigravity google-ultra-suite plugin, which reads the same
// ledger). The @Signature directive is part of what the entity service
// accepts; do not reformat or "clean up" these strings.
const listCreditsQuery = `query ListCredits($name: String!, $pageSize: Int = 20000, $pageToken: String = "", $orderBy: [IN_tools_build_defs_graphql_SortOrder!] = [], $filter: String = "") @NullProto @Signature(bytes: "2/Tnj+DnwzDnsPtIISAx3z9c2Sj0ujUz7aCajSSMKowrM=") { creditsQuery { listCredits(name: $name, pageSize: $pageSize, pageToken: $pageToken, orderBy: $orderBy, filter: $filter) { data { name billingAccountName value { currencyCode units nanos } remainingAmount { currencyCode units nanos } creationDate startTime endTime recurrencePeriod { count unit } displayName promotionInfo { campaignId incentiveId offerId } creditScopeRules { isBlacklist serviceProvider serviceFamily sku { name description } } categoryInfo { creditType creditAnnotation } } } } }`

const getTrialStatusQuery = `query GetAccountTrialStatus($billingAccountName: String!) @Signature(bytes: "2/yHKIDQZd14ge2f+G8MbPLewH/zRBhe5YxJd4yHWDYmc=") { getAccountTrialStatus(billingAccountName: $billingAccountName) { billingAccountTrialStatus { accountId startTime expirationTime endTime creditRemainingMicros creditRemainingCurrencyCode creditGrantedMicros state trialType } } }`

func (GCPCredits) Name() string            { return "gcp-credits" }
func (GCPCredits) Title() string           { return "GCP Credits" }
func (GCPCredits) Interval() time.Duration { return 30 * time.Minute }

// Collect lists the account's billing accounts, reads every grant from the
// credits ledger and folds them into one card (a series row per grant).
func (GCPCredits) Collect(ctx context.Context, d *Deps) ([]model.Snapshot, error) {
	cookie := gcpCreditsCookie(ctx, d)
	if cookie == "" {
		return nil, fmt.Errorf("%w: no cookie; enable browser cookies or paste gcp_cookie", ErrNotConfigured)
	}

	// A rejected session pauses automatic polling until a new cookie appears;
	// manual refreshes probe upstream once so the user can test recovery now.
	if !isManualRefresh(ctx) && d.Setting(ctx, "gcp_credits_auth_state") == "expired" {
		if d.Setting(ctx, "gcp_credits_cookie_fp") == shortFingerprint(cookie) {
			if d.UsesBrowserCookies(ctx) {
				return nil, fmt.Errorf("%w: waiting for Chrome to refresh Google session", ErrExpiredAuth)
			}
			return nil, fmt.Errorf("%w: session paused, update the cookie", ErrExpiredAuth)
		}
		_ = d.Store.Delete(ctx, "gcp_credits_auth_state")
	}

	auth, err := sapisidAuth(cookie, gcpCreditsOrigin)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExpiredAuth, err)
	}
	client := &gcpCreditsClient{
		d:      d,
		cookie: cookie,
		auth:   auth,
		apiKey: d.SettingDefault(ctx, "gcp_pantheon_key", defaultPantheonKey),
	}

	accounts, err := client.billingAccounts(ctx, d.SettingDefault(ctx, "gcp_credits_accounts_endpoint", defaultBillingAccountsEndpoint))
	if err != nil {
		if errors.Is(err, errGCPCreditsAuth) {
			return nil, gcpCreditsAuthError(ctx, d, cookie, err)
		}
		return nil, err
	}
	// The session answered: any earlier rejection is over.
	if d.Setting(ctx, "gcp_credits_auth_state") != "" {
		_ = d.Store.Delete(ctx, "gcp_credits_auth_state")
		_ = d.Store.Delete(ctx, "gcp_credits_cookie_fp")
	}

	graphqlBase := d.SettingDefault(ctx, "gcp_credits_graphql_base", defaultConsoleGraphQLBase)
	var items []gcpCreditItem
	var graphqlErr error
	for _, acc := range accounts {
		accItems, err := client.listCredits(ctx, graphqlBase, acc)
		if err != nil {
			if errors.Is(err, errGCPCreditsAuth) {
				return nil, gcpCreditsAuthError(ctx, d, cookie, err)
			}
			graphqlErr = err
		}
		items = append(items, accItems...)
		if len(accItems) == 0 {
			// The ledger has nothing for this account; the free-trial
			// status lives behind a second query (the reference
			// implementation's fallback). Its failures are swallowed:
			// a missing trial must not mask the ledger's answer.
			if trial, terr := client.trialStatus(ctx, graphqlBase, acc); terr == nil && trial != nil {
				items = append(items, *trial)
			} else if terr != nil {
				d.Log.Printf("gcp-credits: trial status for %s: %v", acc.ID, terr)
			}
		}
	}
	if len(items) == 0 && graphqlErr != nil {
		return nil, graphqlErr
	}

	snap := buildGCPCreditsSnapshot(accounts, items, time.Now().UTC())
	return []model.Snapshot{snap}, nil
}

// HasFreshCredentials reports whether a paused GCP Credits session now sees
// a new cookie (for example after Chrome rotated Google's session cookies).
func (GCPCredits) HasFreshCredentials(ctx context.Context, d *Deps) bool {
	if d.Setting(ctx, "gcp_credits_auth_state") != "expired" {
		return false
	}
	cookie := gcpCreditsCookie(ctx, d)
	return cookie != "" && d.Setting(ctx, "gcp_credits_cookie_fp") != shortFingerprint(cookie)
}

// gcpCreditsCookie prefers the live browser session over a pasted cookie.
func gcpCreditsCookie(ctx context.Context, d *Deps) string {
	if header, ok := d.BrowserCookies(ctx, "cloudbilling.clients6.google.com", googleCookieNames); ok {
		return header
	}
	return d.Setting(ctx, "gcp_cookie")
}

// errGCPCreditsAuth marks a 401/403 from the clients6 endpoints so Collect
// can apply the pause convention after the helper returns.
var errGCPCreditsAuth = fmt.Errorf("gcp-credits: session rejected")

// gcpCreditsAuthError records the pause markers and phrases the rejection
// the way the other cookie collectors do.
func gcpCreditsAuthError(ctx context.Context, d *Deps, cookie string, cause error) error {
	_ = d.Store.Set(ctx, "gcp_credits_auth_state", "expired")
	_ = d.Store.Set(ctx, "gcp_credits_cookie_fp", shortFingerprint(cookie))
	if d.UsesBrowserCookies(ctx) {
		return fmt.Errorf("%w: waiting for Chrome to refresh Google session (%v)", ErrExpiredAuth, cause)
	}
	return fmt.Errorf("%w: %v", ErrExpiredAuth, cause)
}

// billingAccount is one Cloud Billing account of the signed-in user.
type billingAccount struct {
	Name         string // billingAccounts/<id>
	ID           string
	DisplayName  string
	CurrencyCode string
}

// gcpCreditItem is one grant of the credits ledger, amounts already rounded
// to cents the way the reference implementation reports them.
type gcpCreditItem struct {
	accountID string
	label     string
	currency  string
	granted   float64
	remaining float64
	endTime   *time.Time
	expired   bool
}

// gcpCreditsClient carries one collection's session material.
type gcpCreditsClient struct {
	d      *Deps
	cookie string
	auth   string
	apiKey string
}

// call issues one clients6 request with the console's own headers and the
// Pantheon frontend key appended, as the console frontend itself does.
func (c *gcpCreditsClient) call(ctx context.Context, method, rawURL string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(raw)
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL+sep+"key="+url.QueryEscape(c.apiKey), body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Origin", gcpCreditsOrigin)
	req.Header.Set("Referer", gcpCreditsOrigin+"/")
	req.Header.Set("X-Goog-AuthUser", "0")
	req.Header.Set("Cookie", c.cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0 Safari/537.36")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.d.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := readLimited(resp.Body, 4<<20)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

// billingAccounts lists the user's billing accounts, preferring the open
// ones (and falling back to the first, like the reference implementation).
func (c *gcpCreditsClient) billingAccounts(ctx context.Context, endpoint string) ([]billingAccount, error) {
	status, body, err := c.call(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: HTTP %d: %s", errGCPCreditsAuth, status, snippet(body))
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: HTTP 429: %s", ErrRateLimited, snippet(body))
	default:
		return nil, fmt.Errorf("gcp-credits: billing accounts: HTTP %d: %s", status, snippet(body))
	}

	var resp struct {
		BillingAccounts []struct {
			Name         string `json:"name"`
			Open         *bool  `json:"open"`
			DisplayName  string `json:"displayName"`
			CurrencyCode string `json:"currencyCode"`
		} `json:"billingAccounts"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("gcp-credits: decode billing accounts: %w", err)
	}

	var open []billingAccount
	var first *billingAccount
	for _, a := range resp.BillingAccounts {
		acc := billingAccount{
			Name:         a.Name,
			ID:           strings.TrimPrefix(a.Name, "billingAccounts/"),
			DisplayName:  a.DisplayName,
			CurrencyCode: a.CurrencyCode,
		}
		if first == nil {
			first = &acc
		}
		if a.Open == nil || *a.Open {
			open = append(open, acc)
		}
	}
	if len(open) > 0 {
		return open, nil
	}
	if first != nil {
		return []billingAccount{*first}, nil
	}
	return nil, fmt.Errorf("gcp-credits: no billing accounts for this Google account")
}

// rawCredit is one ledger row of the ListCredits reply.
type rawCredit struct {
	Name            string     `json:"name"`
	Value           protoMoney `json:"value"`
	RemainingAmount protoMoney `json:"remainingAmount"`
	EndTime         string     `json:"endTime"`
	DisplayName     string     `json:"displayName"`
}

// listCredits runs the console's ListCredits GraphQL for one account.
func (c *gcpCreditsClient) listCredits(ctx context.Context, base string, acc billingAccount) ([]gcpCreditItem, error) {
	payload := map[string]any{
		"operationName": "ListCredits",
		"query":         listCreditsQuery,
		"variables":     map[string]any{"name": acc.Name},
	}
	status, body, err := c.call(ctx, http.MethodPost, base+listCreditsPath, payload)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: ListCredits HTTP %d: %s", errGCPCreditsAuth, status, snippet(body))
	case http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: HTTP 429: %s", ErrRateLimited, snippet(body))
	default:
		return nil, fmt.Errorf("gcp-credits: ListCredits: HTTP %d: %s", status, snippet(body))
	}

	var envelope []struct {
		Results []struct {
			Data struct {
				CreditsQuery struct {
					ListCredits struct {
						Data []rawCredit `json:"data"`
					} `json:"listCredits"`
				} `json:"creditsQuery"`
			} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("gcp-credits: decode ListCredits: %w", err)
	}
	if len(envelope) == 0 || len(envelope[0].Results) == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	var items []gcpCreditItem
	for _, rc := range envelope[0].Results[0].Data.CreditsQuery.ListCredits.Data {
		currency := rc.RemainingAmount.CurrencyCode
		if currency == "" {
			currency = rc.Value.CurrencyCode
		}
		if currency == "" {
			currency = acc.CurrencyCode
		}
		end := parseProtoTimestamp(rc.EndTime)
		items = append(items, gcpCreditItem{
			accountID: acc.ID,
			label:     normalizeCreditDisplayName(rc.DisplayName),
			currency:  currency,
			granted:   roundMoney(parseMoney(rc.Value)),
			remaining: roundMoney(parseMoney(rc.RemainingAmount)),
			endTime:   end,
			expired:   end != nil && !end.After(now),
		})
	}
	return items, nil
}

// trialStatus runs the FreeTrial fallback query for an account the ledger
// had nothing for. A grant of zero (or an unparseable reply) yields no item.
func (c *gcpCreditsClient) trialStatus(ctx context.Context, base string, acc billingAccount) (*gcpCreditItem, error) {
	payload := map[string]any{
		"operationName": "GetAccountTrialStatus",
		"query":         getTrialStatusQuery,
		"variables":     map[string]any{"billingAccountName": acc.Name},
	}
	status, body, err := c.call(ctx, http.MethodPost, base+freeTrialPath, payload)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("gcp-credits: trial status: HTTP %d: %s", status, snippet(body))
	}

	var envelope []struct {
		Results []struct {
			Data struct {
				GetAccountTrialStatus struct {
					BillingAccountTrialStatus struct {
						StartTime                   string          `json:"startTime"`
						ExpirationTime              string          `json:"expirationTime"`
						EndTime                     string          `json:"endTime"`
						CreditGrantedMicros         json.RawMessage `json:"creditGrantedMicros"`
						CreditRemainingMicros       json.RawMessage `json:"creditRemainingMicros"`
						CreditRemainingCurrencyCode string          `json:"creditRemainingCurrencyCode"`
					} `json:"billingAccountTrialStatus"`
				} `json:"getAccountTrialStatus"`
			} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("gcp-credits: decode trial status: %w", err)
	}
	if len(envelope) == 0 || len(envelope[0].Results) == 0 {
		return nil, nil
	}
	ts := envelope[0].Results[0].Data.GetAccountTrialStatus.BillingAccountTrialStatus
	grantedMicros := flexInt64(ts.CreditGrantedMicros)
	if grantedMicros <= 0 {
		return nil, nil
	}
	currency := ts.CreditRemainingCurrencyCode
	if currency == "" {
		currency = acc.CurrencyCode
	}
	end := parseProtoTimestamp(firstNonEmpty(ts.ExpirationTime, ts.EndTime))
	return &gcpCreditItem{
		accountID: acc.ID,
		label:     "GCP 免费试用赠金",
		currency:  currency,
		granted:   roundMoney(float64(grantedMicros) / 1e6),
		remaining: roundMoney(float64(flexInt64(ts.CreditRemainingMicros)) / 1e6),
		endTime:   end,
		expired:   end != nil && !end.After(time.Now().UTC()),
	}, nil
}

// buildGCPCreditsSnapshot folds every grant into the card, following the
// reference implementation's aggregation: live grants win over expired ones,
// and the headline follows the currency of the first live grant (normally
// the first open account's currency); other currencies stay out of the
// totals and are named in the note instead.
func buildGCPCreditsSnapshot(accounts []billingAccount, items []gcpCreditItem, now time.Time) model.Snapshot {
	var active []gcpCreditItem
	for _, it := range items {
		if !it.expired {
			active = append(active, it)
		}
	}
	effective := active
	if len(effective) == 0 {
		effective = items
	}

	currency := "USD"
	if len(effective) > 0 && effective[0].currency != "" {
		currency = effective[0].currency
	} else if len(accounts) > 0 && accounts[0].CurrencyCode != "" {
		currency = accounts[0].CurrencyCode
	}

	var same []gcpCreditItem
	otherCurrencies := map[string]bool{}
	for _, it := range effective {
		if it.currency == currency {
			same = append(same, it)
		} else if it.currency != "" {
			otherCurrencies[it.currency] = true
		}
	}

	var totalGranted, totalRemaining float64
	for _, it := range same {
		totalGranted += it.granted
		totalRemaining += it.remaining
	}
	totalGranted = roundMoney(totalGranted)
	totalRemaining = roundMoney(totalRemaining)

	// The card's reset is the soonest expiry that still has money on it.
	var resetAt *time.Time
	for _, it := range same {
		if it.remaining > 0 && it.endTime != nil && (resetAt == nil || it.endTime.Before(*resetAt)) {
			resetAt = it.endTime
		}
	}
	if resetAt == nil && len(same) > 0 {
		resetAt = same[0].endTime
	}

	series := make([]model.Series, 0, len(same))
	for _, it := range same {
		series = append(series, model.Series{
			Label:     it.label,
			Remaining: it.remaining,
			Total:     it.granted,
			Unit:      it.currency,
			ResetAt:   it.endTime,
		})
	}

	primary := accounts[0]
	note := primary.ID
	if primary.DisplayName != "" {
		note = primary.DisplayName + " · " + primary.ID
	}
	var extras []string
	if len(accounts) > 1 {
		extras = append(extras, fmt.Sprintf("%d billing accounts, totals in %s", len(accounts), currency))
	}
	if len(otherCurrencies) > 0 {
		var codes []string
		for code := range otherCurrencies {
			codes = append(codes, code)
		}
		extras = append(extras, "excludes "+strings.Join(codes, ", "))
	}
	if len(extras) > 0 {
		note += " · " + strings.Join(extras, " · ")
	}

	status := model.StatusOK
	if totalRemaining <= 0 {
		status = model.StatusWarning
	}

	return model.Snapshot{
		Provider:  "gcp-credits",
		Metric:    "gcp_credits_remaining",
		Label:     "Promotional credits",
		Remaining: totalRemaining,
		Total:     totalGranted,
		Unit:      currency,
		Note:      note,
		ResetAt:   resetAt,
		Status:    status,
		Series:    series,
		UpdatedAt: now,
	}
}

// protoMoney is a protobuf Money value as the entity service renders it:
// units as a string, nanos as a number, either possibly absent.
type protoMoney struct {
	CurrencyCode string
	Units        int64
	Nanos        int64
}

// UnmarshalJSON accepts units/nanos in both their string and number forms.
func (m *protoMoney) UnmarshalJSON(raw []byte) error {
	var wire struct {
		CurrencyCode string          `json:"currencyCode"`
		Units        json.RawMessage `json:"units"`
		Nanos        json.RawMessage `json:"nanos"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	m.CurrencyCode = wire.CurrencyCode
	m.Units = flexInt64(wire.Units)
	m.Nanos = flexInt64(wire.Nanos)
	return nil
}

// parseMoney converts a protobuf Money into a decimal amount. units and
// nanos are both signed and carry the same sign (nanos is the fractional
// part), so plain addition holds for negative amounts too: -5 units with
// -500000000 nanos is -5.5, not -4.5.
func parseMoney(m protoMoney) float64 {
	return float64(m.Units) + float64(m.Nanos)/1e9
}

// flexInt64 reads an integer rendered either as a JSON string ("15821") or
// as a JSON number (15821), as protobuf JSON does for 64-bit fields.
func flexInt64(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return n
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f)
	}
	return 0
}

// roundMoney rounds to cents with correct sign handling (math.Round, unlike
// the truncating helper the BigQuery collector uses for its sums).
func roundMoney(v float64) float64 {
	return math.Round(v*100) / 100
}

// parseProtoTimestamp parses an RFC 3339 timestamp, nil for empty/invalid.
func parseProtoTimestamp(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	u := t.UTC()
	return &u
}

var creditTypeSuffixPattern = regexp.MustCompile(`(?i)\s*-\s*CREDIT_TYPE_[A-Z_]+$`)

// normalizeCreditDisplayName shortens a ledger display name the way the
// reference implementation does for the panel: known programmes get their
// short names, everything else loses its trailing "- CREDIT_TYPE_…" tag.
func normalizeCreditDisplayName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "GCP 赠金"
	}
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "google developer program"):
		return "Google Developer Program 会员赠金"
	case strings.Contains(lower, "free trial"):
		return "GCP $300 免费试用赠金"
	case strings.Contains(lower, "startup"):
		return "Google for Startups 初创赠金"
	}
	return creditTypeSuffixPattern.ReplaceAllString(s, "")
}
