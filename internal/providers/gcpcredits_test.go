package providers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseMoney(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want float64
	}{
		{"string units with nanos", `{"currencyCode":"JPY","units":"10456","nanos":590000000}`, 10456.59},
		{"whole amount", `{"currencyCode":"JPY","units":"15921","nanos":0}`, 15921},
		{"number units", `{"currencyCode":"USD","units":300,"nanos":0}`, 300},
		{"nanos only", `{"currencyCode":"USD","units":"0","nanos":500000000}`, 0.5},
		{"negative with negative nanos", `{"currencyCode":"USD","units":"-5","nanos":-500000000}`, -5.5},
		{"negative whole", `{"currencyCode":"USD","units":-5,"nanos":0}`, -5},
		{"negative nanos only", `{"currencyCode":"USD","units":"0","nanos":-250000000}`, -0.25},
		{"empty", `{}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m protoMoney
			if err := json.Unmarshal([]byte(tc.wire), &m); err != nil {
				t.Fatal(err)
			}
			if got := parseMoney(m); got != tc.want {
				t.Fatalf("parseMoney(%s) = %v, want %v", tc.wire, got, tc.want)
			}
		})
	}
	// Direct construction, the signed-nanos case protobuf guarantees.
	if got := parseMoney(protoMoney{Units: -5, Nanos: -500000000}); got != -5.5 {
		t.Fatalf("parseMoney(-5, -0.5e9) = %v, want -5.5", got)
	}
}

const gcpBillingAccountsFixture = `{"billingAccounts":[{"name":"billingAccounts/014E57-835987-A14564","open":true,"displayName":"20261104","currencyCode":"JPY"}]}`

// Two Developer Program grants in JPY, mirroring the observed ledger: the
// November grant partially spent, the December grant untouched.
const gcpListCreditsFixture = `[{"results":[{"data":{"creditsQuery":{"listCredits":{"data":[
{"name":"billingAccounts/014E57-835987-A14564/credits/aaa","billingAccountName":"billingAccounts/014E57-835987-A14564","displayName":"Google Developer Program - CREDIT_TYPE_DEVELOPER_PROGRAM","value":{"currencyCode":"JPY","units":"15821","nanos":0},"remainingAmount":{"currencyCode":"JPY","units":"10456","nanos":590000000},"startTime":"2026-11-04T04:03:37Z","endTime":"2027-11-04T04:03:37Z","categoryInfo":{"creditType":"DEVELOPER_PROGRAM"}},
{"name":"billingAccounts/014E57-835987-A14564/credits/bbb","billingAccountName":"billingAccounts/014E57-835987-A14564","displayName":"Google Developer Program - CREDIT_TYPE_DEVELOPER_PROGRAM","value":{"currencyCode":"JPY","units":"15921","nanos":0},"remainingAmount":{"currencyCode":"JPY","units":"15921","nanos":0},"startTime":"2026-12-04T04:03:38Z","endTime":"2027-12-04T04:03:38Z","categoryInfo":{"creditType":"DEVELOPER_PROGRAM"}}
]}}}}]}]`

const gcpEmptyTrialFixture = `[{"results":[{"data":{"getAccountTrialStatus":{"billingAccountTrialStatus":{"accountId":"014E57-835987-A14564","creditGrantedMicros":0,"creditRemainingMicros":0}}}}]}]`

func gcpCreditsTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "SAPISIDHASH ") {
			http.Error(w, "no sapisid auth", http.StatusUnauthorized)
			return
		}
		if !strings.Contains(r.Header.Get("Cookie"), "SAPISID=xyz") {
			http.Error(w, "no session", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("key") == "" {
			http.Error(w, "missing pantheon key", http.StatusBadRequest)
			return
		}
		switch {
		case r.URL.Path == "/v1/billingAccounts":
			_, _ = w.Write([]byte(gcpBillingAccountsFixture))
		case strings.Contains(r.URL.Path, "BillingpricefactorsEntityService"):
			// The GraphQL document must arrive verbatim, signature included.
			var payload struct {
				OperationName string `json:"operationName"`
				Query         string `json:"query"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "bad payload", http.StatusBadRequest)
				return
			}
			if payload.OperationName != "ListCredits" || !strings.Contains(payload.Query, `@Signature(bytes: "2/Tnj+DnwzDnsPtIISAx3z9c2Sj0ujUz7aCajSSMKowrM=")`) {
				http.Error(w, "query not verbatim", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(gcpListCreditsFixture))
		case strings.Contains(r.URL.Path, "FreetrialEntityService"):
			_, _ = w.Write([]byte(gcpEmptyTrialFixture))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGCPCreditsCollect(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)
	srv := gcpCreditsTestServer(t)

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gcp_cookie", "SID=abc; SAPISID=xyz")
	_ = d.Store.Set(ctx, "gcp_credits_accounts_endpoint", srv.URL+"/v1/billingAccounts")
	_ = d.Store.Set(ctx, "gcp_credits_graphql_base", srv.URL)

	snaps, err := GCPCredits{}.Collect(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 {
		t.Fatalf("snapshots = %d, want 1", len(snaps))
	}
	sn := snaps[0]
	if sn.Provider != "gcp-credits" || sn.Metric != "gcp_credits_remaining" {
		t.Fatalf("snapshot identity = %q/%q", sn.Provider, sn.Metric)
	}
	if sn.Remaining != 26377.59 {
		t.Fatalf("remaining = %v, want 26377.59", sn.Remaining)
	}
	if sn.Total != 31742 {
		t.Fatalf("total = %v, want 31742", sn.Total)
	}
	if sn.Unit != "JPY" {
		t.Fatalf("unit = %q, want JPY", sn.Unit)
	}
	if len(sn.Series) != 2 {
		t.Fatalf("series = %d, want 2", len(sn.Series))
	}
	if sn.Series[0].Remaining != 10456.59 || sn.Series[0].Total != 15821 {
		t.Fatalf("first series = %+v", sn.Series[0])
	}
	if sn.Series[1].Remaining != 15921 || sn.Series[1].Total != 15921 {
		t.Fatalf("second series = %+v", sn.Series[1])
	}
	if sn.Series[0].Label != "Google Developer Program 会员赠金" {
		t.Fatalf("series label = %q", sn.Series[0].Label)
	}
	wantReset := time.Date(2027, 11, 4, 4, 3, 37, 0, time.UTC)
	if sn.ResetAt == nil || !sn.ResetAt.Equal(wantReset) {
		t.Fatalf("reset_at = %v, want %v (soonest expiry with money left)", sn.ResetAt, wantReset)
	}
	if !strings.Contains(sn.Note, "014E57-835987-A14564") {
		t.Fatalf("note lost the billing account: %q", sn.Note)
	}
}

func TestGCPCreditsUnconfiguredWithoutCookie(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(gcpBillingAccountsFixture))
	}))
	defer srv.Close()

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gcp_credits_accounts_endpoint", srv.URL+"/v1/billingAccounts")

	_, err := GCPCredits{}.Collect(ctx, d)
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0 (no cookie must not send requests)", got)
	}
}

func TestGCPCreditsPausesOnForbidden(t *testing.T) {
	ctx := context.Background()
	d := newTestDeps(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()

	_ = d.Store.Set(ctx, "browser_cookies", "off")
	_ = d.Store.Set(ctx, "gcp_cookie", "SID=abc; SAPISID=old")
	_ = d.Store.Set(ctx, "gcp_credits_accounts_endpoint", srv.URL+"/v1/billingAccounts")
	_ = d.Store.Set(ctx, "gcp_credits_graphql_base", srv.URL)

	if _, err := (GCPCredits{}).Collect(ctx, d); !errors.Is(err, ErrExpiredAuth) {
		t.Fatalf("first collect err = %v, want ErrExpiredAuth", err)
	}
	if _, err := (GCPCredits{}).Collect(ctx, d); !errors.Is(err, ErrExpiredAuth) {
		t.Fatalf("second collect err = %v, want ErrExpiredAuth", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (paused session must not re-probe)", got)
	}

	// A different cookie resumes immediately.
	_ = d.Store.Set(ctx, "gcp_cookie", "SID=abc; SAPISID=new")
	if _, err := (GCPCredits{}).Collect(ctx, d); !errors.Is(err, ErrExpiredAuth) {
		t.Fatalf("third collect err = %v, want ErrExpiredAuth from the still-forbidding server", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (new cookie must probe again)", got)
	}
}

func TestNormalizeCreditDisplayName(t *testing.T) {
	cases := map[string]string{
		"": "GCP 赠金",
		"Google Developer Program - CREDIT_TYPE_DEVELOPER_PROGRAM": "Google Developer Program 会员赠金",
		"Free Trial": "GCP $300 免费试用赠金",
		"Google for Startups Cloud Program - CREDIT_TYPE_STARTUP": "Google for Startups 初创赠金",
		"Some Promo - CREDIT_TYPE_PROMOTIONAL":                    "Some Promo",
		"Plain Name":                                              "Plain Name",
	}
	for in, want := range cases {
		if got := normalizeCreditDisplayName(in); got != want {
			t.Fatalf("normalizeCreditDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}
