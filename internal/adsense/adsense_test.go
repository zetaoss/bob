package adsense

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bob/internal/config"
)

func newTestHandler(t *testing.T, payments string) (*Handler, *int) {
	t.Helper()
	tokens := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokens++
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("client_id") != "id" || r.FormValue("client_secret") != "secret" || r.FormValue("refresh_token") != "refresh" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/accounts":
			_, _ = io.WriteString(w, `{"accounts":[{"name":"accounts/pub-1"}]}`)
		case "/v2/accounts/pub-1/payments":
			_, _ = io.WriteString(w, payments)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	h := NewHandler(config.AdSenseConfig{ClientID: "id", ClientSecret: "secret", RefreshToken: "refresh"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.apiURL, h.tokenURL = srv.URL+"/v2/", srv.URL+"/token"
	return h, &tokens
}

func serve(h http.Handler, method, path string) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w.Code, strings.TrimSpace(w.Body.String())
}

func TestPaymentsReturnsOnlyPaidAdSense(t *testing.T) {
	h, tokens := newTestHandler(t, `{"payments":[
		{"name":"accounts/pub-1/payments/unpaid","amount":"$99.99"},
		{"name":"accounts/pub-1/payments/youtube-unpaid","amount":"$1.00"},
		{"name":"accounts/pub-1/payments/youtube-20261121","date":{"year":2026,"month":11,"day":21},"amount":"$2.00"},
		{"name":"accounts/pub-1/payments/20261121","date":{"year":2026,"month":11,"day":21},"amount":"$1,234.57"},
		{"name":"accounts/pub-1/payments/20261002","date":{"year":2026,"month":10,"day":2},"amount":"$120.00"}]}`)
	want := `{"status":"ok","result":[{"date":"2026-10-02","amount":120,"currency":"USD"},{"date":"2026-11-21","amount":1234.57,"currency":"USD"}]}`
	for range 2 {
		if code, body := serve(h, http.MethodGet, "/payments"); code != http.StatusOK || body != want {
			t.Fatalf("%d %s", code, body)
		}
	}
	if *tokens != 1 {
		t.Errorf("token requests=%d, want 1", *tokens)
	}
}

func TestPaymentsErrors(t *testing.T) {
	h, _ := newTestHandler(t, `{"payments":[{"name":"accounts/pub-1/payments/20261121","date":{"year":2026,"month":11,"day":21},"amount":"about ten"}]}`)
	if code, body := serve(h, http.MethodGet, "/payments"); code != http.StatusBadGateway || !strings.Contains(body, "2026-11-21") {
		t.Errorf("bad amount: %d %s", code, body)
	}
	if code, _ := serve(h, http.MethodGet, "/reports"); code != http.StatusNotFound {
		t.Errorf("unknown path: %d", code)
	}
	if code, _ := serve(h, http.MethodPost, "/payments"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", code)
	}
	h.cfg.RefreshToken = "revoked"
	h.token = ""
	if code, body := serve(h, http.MethodGet, "/payments"); code != http.StatusBadGateway || !strings.Contains(body, "invalid_grant") {
		t.Errorf("revoked token: %d %s", code, body)
	}
}

func TestParseAmount(t *testing.T) {
	tests := map[string]struct {
		amount   float64
		currency string
	}{
		"$1,234.57":   {1234.57, "USD"},
		"US$1,234.57": {1234.57, "USD"},
		"₩1,234,567":  {1234567, "KRW"},
		"¥1,235 JPY":  {1235, "JPY"},
		"£87.65":      {87.65, "GBP"},
		"-$3.10":      {-3.10, "USD"},
		"KRW 12,000":  {12000, "KRW"},
		"CA$5.00 CAD": {5, "CAD"},
	}
	for raw, want := range tests {
		amount, currency, err := parseAmount(raw)
		if err != nil || amount != want.amount || currency != want.currency {
			t.Errorf("parseAmount(%q)=%v %q %v", raw, amount, currency, err)
		}
	}
	for _, raw := range []string{"", "$", "¥100", "12.00"} {
		if amount, currency, err := parseAmount(raw); err == nil {
			t.Errorf("parseAmount(%q)=%v %q, want an error", raw, amount, currency)
		}
	}
}
