// Package adsense serves the payments an AdSense account has received.
package adsense

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bob/internal/config"
)

// Payment is one amount Google paid. Date is the day it was credited, in AdSense's billing time zone.
type Payment struct {
	Date     string  `json:"date"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

type Handler struct {
	cfg      config.AdSenseConfig
	apiURL   string
	tokenURL string
	client   *http.Client
	log      *slog.Logger

	mu      sync.Mutex
	token   string
	expires time.Time
}

func NewHandler(cfg config.AdSenseConfig, log *slog.Logger) *Handler {
	return &Handler{
		cfg:      cfg,
		apiURL:   "https://adsense.googleapis.com/v2/",
		tokenURL: "https://oauth2.googleapis.com/token",
		client:   &http.Client{Timeout: 20 * time.Second},
		log:      log,
	}
}

type response struct {
	Status string `json:"status"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ServeHTTP serves GET /payments: the paid AdSense earnings the API lists, oldest first. In 2026-12 it
// listed only the latest one. Unpaid balances and YouTube payments are left out.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/payments" {
		writeJSON(w, http.StatusNotFound, response{Status: "error", Error: "not found"})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, response{Status: "error", Error: "method not allowed"})
		return
	}
	payments, err := h.payments(r.Context())
	if err != nil {
		h.log.Error("adsense payments failed", "error", err)
		writeJSON(w, http.StatusBadGateway, response{Status: "error", Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, response{Status: "ok", Result: payments})
}

func (h *Handler) payments(ctx context.Context) ([]Payment, error) {
	var accounts struct {
		Accounts []struct {
			Name string `json:"name"`
		} `json:"accounts"`
	}
	if err := h.get(ctx, "accounts", &accounts); err != nil {
		return nil, fmt.Errorf("adsense accounts api: %w", err)
	}
	out := []Payment{}
	for _, account := range accounts.Accounts {
		var list struct {
			Payments []struct {
				Name   string `json:"name"`
				Amount string `json:"amount"`
				Date   *struct {
					Year  int `json:"year"`
					Month int `json:"month"`
					Day   int `json:"day"`
				} `json:"date"`
			} `json:"payments"`
		}
		if err := h.get(ctx, account.Name+"/payments", &list); err != nil {
			return nil, fmt.Errorf("adsense payments api: %w", err)
		}
		for _, p := range list.Payments {
			if p.Date == nil || strings.Contains(p.Name, "/payments/youtube-") {
				continue
			}
			date := fmt.Sprintf("%04d-%02d-%02d", p.Date.Year, p.Date.Month, p.Date.Day)
			amount, currency, err := parseAmount(p.Amount)
			if err != nil {
				return nil, fmt.Errorf("payment of %s: %w", date, err)
			}
			out = append(out, Payment{Date: date, Amount: amount, Currency: currency})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

var (
	amountNumber = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)
	amountCode   = regexp.MustCompile(`\b[A-Z]{3}\b`)
	symbolCodes  = map[string]string{"$": "USD", "US$": "USD", "₩": "KRW", "€": "EUR", "£": "GBP"}
)

// parseAmount reads AdSense's formatted amounts, such as "$1,234.57" and "¥1,235 JPY".
func parseAmount(raw string) (float64, string, error) {
	digits := amountNumber.FindString(raw)
	amount, err := strconv.ParseFloat(strings.ReplaceAll(digits, ",", ""), 64)
	if err != nil {
		return 0, "", fmt.Errorf("unknown amount format %q", raw)
	}
	if strings.ContainsAny(raw, "-−(") {
		amount = -amount
	}
	if code := amountCode.FindString(raw); code != "" {
		return amount, code, nil
	}
	symbol := strings.Trim(strings.Replace(raw, digits, "", 1), "-−() \u00a0")
	if code, ok := symbolCodes[symbol]; ok {
		return amount, code, nil
	}
	return 0, "", fmt.Errorf("unknown currency in %q", raw)
}

func (h *Handler) get(ctx context.Context, path string, out any) error {
	token, err := h.accessToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.apiURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return h.do(req, out)
}

func (h *Handler) accessToken(ctx context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.token != "" && time.Now().Before(h.expires) {
		return h.token, nil
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {h.cfg.ClientID},
		"client_secret": {h.cfg.ClientSecret},
		"refresh_token": {h.cfg.RefreshToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := h.do(req, &out); err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("token request: missing access_token")
	}
	h.token = out.AccessToken
	h.expires = time.Now().Add(time.Duration(out.ExpiresIn)*time.Second - 5*time.Minute)
	return h.token, nil
}

func (h *Handler) do(req *http.Request, out any) error {
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%d %s", resp.StatusCode, string(b))
	}
	return json.Unmarshal(b, out)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
