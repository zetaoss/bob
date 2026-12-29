package google

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bob/internal/config"
)

const (
	gaScope  = "https://www.googleapis.com/auth/analytics.readonly"
	gscScope = "https://www.googleapis.com/auth/webmasters.readonly"
)

// GARow is one GA4 timeslot: RFC3339 UTC for hour, the property's local date (YYYY-MM-DD) for day,
// or month (YYYY-MM) for month. ThroughDate is set for month rows as the last date included in the query.
type GARow struct {
	Timeslot        string `json:"timeslot"`
	Sessions        int    `json:"sessions"`
	ScreenPageViews int    `json:"screen_page_views"`
	ActiveUsers     int    `json:"active_users"`
	ThroughDate     string `json:"through_date,omitempty"`
}

// GSCRow is one Search Console timeslot: RFC3339 UTC for hour, YYYY-MM-DD for day. CTR is a
// percentage; CTR and position are rounded to 4 decimals.
type GSCRow struct {
	Timeslot    string  `json:"timeslot"`
	Clicks      int     `json:"clicks"`
	Impressions int     `json:"impressions"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"`
}

type Handler struct {
	tokens       *tokenSource
	propertyID   string
	siteURL      string
	gaURL        string
	gscURL       string
	inspectURL   string
	bigQueryURL  string
	billingTable string
	client       *http.Client
	now          func() time.Time
	log          *slog.Logger
}

// gscLoc is the time zone Search Console reports hours in.
var gscLoc, _ = time.LoadLocation("America/Los_Angeles")

func NewHandler(cfg config.GoogleConfig, log *slog.Logger) (*Handler, error) {
	sa, key, err := parseServiceAccount(cfg.ServiceAccount)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	return &Handler{
		tokens:       &tokenSource{sa: sa, key: key, client: client},
		propertyID:   cfg.GAPropertyID,
		siteURL:      cfg.GSCSiteURL,
		gaURL:        "https://analyticsdata.googleapis.com/v1beta/properties/",
		gscURL:       "https://searchconsole.googleapis.com/webmasters/v3/sites/",
		inspectURL:   "https://searchconsole.googleapis.com/v1/urlInspection/index:inspect",
		bigQueryURL:  "https://bigquery.googleapis.com/bigquery/v2/projects/",
		billingTable: cfg.BillingTable,
		client:       client,
		now:          time.Now,
		log:          log,
	}, nil
}

func (h *Handler) utcNow() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}

type response struct {
	Status string `json:"status"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// GA serves GET /report?interval=hour|day|month&since=<...>&until=<...>.
// For hour and day, RFC3339 gives hours starting in [since, until) or property-local dates overlapping it;
// dates (YYYY-MM-DD, both inclusive, property-local) are also accepted.
// For month, since and until are YYYY-MM (both inclusive, property-local).
// The property's time zone comes from the GA response.
func (h *Handler) GA() http.Handler {
	return h.route("/report", h.propertyID != "", true, func(ctx context.Context, interval, since, until string) (any, int, error) {
		if interval == "month" {
			s, err1 := parseMonth(since)
			u, err2 := parseMonth(until)
			if err1 != nil || err2 != nil || u.Before(s) {
				return nil, http.StatusBadRequest, fmt.Errorf("month needs YYYY-MM since <= until")
			}
			rows, err := h.gaMonthlyReport(ctx, s, u)
			return rows, http.StatusBadGateway, err
		}
		if s, err1 := time.Parse(time.RFC3339, since); err1 == nil {
			u, err2 := time.Parse(time.RFC3339, until)
			if err2 != nil || !s.Before(u) {
				return nil, http.StatusBadRequest, fmt.Errorf("need RFC3339 since < until")
			}
			rows, err := h.gaReport(ctx, interval, s, u, true)
			return rows, http.StatusBadGateway, err
		}
		s, err1 := time.Parse(time.DateOnly, since)
		u, err2 := time.Parse(time.DateOnly, until)
		if err1 != nil || err2 != nil || u.Before(s) {
			return nil, http.StatusBadRequest, fmt.Errorf("need RFC3339 since < until or YYYY-MM-DD since <= until")
		}
		rows, err := h.gaReport(ctx, interval, s, u, false)
		return rows, http.StatusBadGateway, err
	})
}

// GSC serves GET /query?interval=hour|day&since=<YYYY-MM-DD>&until=<YYYY-MM-DD> (both inclusive),
// GET /sitemaps and GET /inspect?url=<URL>.
func (h *Handler) GSC() http.Handler {
	query := h.gscQueryRoute()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case h.siteURL == "":
			writeJSON(w, http.StatusNotFound, response{Status: "error", Error: "not found"})
		case r.URL.Path != "/sitemaps" && r.URL.Path != "/inspect":
			query.ServeHTTP(w, r)
		case r.Method != http.MethodGet:
			writeJSON(w, http.StatusMethodNotAllowed, response{Status: "error", Error: "method not allowed"})
		case r.URL.Path == "/sitemaps":
			h.serve(w, "/sitemaps", func() (any, error) { return h.gscSitemaps(r.Context()) })
		default:
			target := r.URL.Query().Get("url")
			if u, err := url.Parse(target); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: "need an absolute http(s) url"})
				return
			}
			h.serve(w, "/inspect", func() (any, error) { return h.gscInspect(r.Context(), target) })
		}
	})
}

// serve writes run's result, or its error with Google's status when Google rate-limited the
// request (429) and 502 otherwise.
func (h *Handler) serve(w http.ResponseWriter, path string, run func() (any, error)) {
	result, err := run()
	if err != nil {
		status := http.StatusBadGateway
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusTooManyRequests {
			status = http.StatusTooManyRequests
		}
		h.log.Error("google report failed", "path", path, "err", err)
		writeJSON(w, status, response{Status: "error", Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, response{Status: "ok", Result: result})
}

func (h *Handler) gscQueryRoute() http.Handler {
	return h.route("/query", true, false, func(ctx context.Context, interval, since, until string) (any, int, error) {
		s, err1 := time.Parse(time.DateOnly, since)
		u, err2 := time.Parse(time.DateOnly, until)
		if err1 != nil || err2 != nil || u.Before(s) {
			return nil, http.StatusBadRequest, fmt.Errorf("need YYYY-MM-DD since <= until")
		}
		rows, err := h.gscQuery(ctx, interval, s, u)
		return rows, http.StatusBadGateway, err
	})
}

func (h *Handler) route(path string, enabled, allowMonth bool, run func(ctx context.Context, interval, since, until string) (any, int, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || !enabled {
			writeJSON(w, http.StatusNotFound, response{Status: "error", Error: "not found"})
			return
		}
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, response{Status: "error", Error: "method not allowed"})
			return
		}
		q := r.URL.Query()
		interval := q.Get("interval")
		if interval != "hour" && interval != "day" && !(allowMonth && interval == "month") {
			msg := "interval must be hour or day"
			if allowMonth {
				msg = "interval must be hour, day or month"
			}
			writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: msg})
			return
		}
		result, status, err := run(r.Context(), interval, q.Get("since"), q.Get("until"))
		if err != nil {
			if status != http.StatusBadRequest {
				h.log.Error("google report failed", "path", path, "err", err)
			}
			writeJSON(w, status, response{Status: "error", Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, response{Status: "ok", Result: result})
	})
}

func parseMonth(raw string) (time.Time, error) {
	if len(raw) != 7 {
		return time.Time{}, fmt.Errorf("invalid month %q", raw)
	}
	return time.Parse("2006-01", raw)
}

func monthEnd(month time.Time) time.Time {
	return time.Date(month.Year(), month.Month()+1, 0, 0, 0, 0, 0, time.UTC)
}

// gaMonthlyReport queries GA4 using the yearMonth dimension for [sinceMonth, untilMonth] inclusive.
// Past months end at the last day of the month; if the range reaches the current month, endDate is "today"
// (interpreted by GA4 in the property time zone). Metric values are parsed strictly so malformed/missing
// values return an error instead of becoming 0.
func (h *Handler) gaMonthlyReport(ctx context.Context, sinceMonth, untilMonth time.Time) ([]GARow, error) {
	now := h.utcNow()
	maxLocalDate := now.Add(14 * time.Hour)
	maxLocalMonth := time.Date(maxLocalDate.Year(), maxLocalDate.Month(), 1, 0, 0, 0, 0, time.UTC)
	if sinceMonth.After(maxLocalMonth) {
		return []GARow{}, nil
	}
	endDate := monthEnd(untilMonth).Format(time.DateOnly)
	if !monthEnd(untilMonth).Before(time.Date(maxLocalDate.Year(), maxLocalDate.Month(), maxLocalDate.Day(), 0, 0, 0, 0, time.UTC)) {
		endDate = "today"
	}
	var payload struct {
		Metadata struct {
			TimeZone string `json:"timeZone"`
		} `json:"metadata"`
		Rows []struct {
			DimensionValues []struct{ Value string } `json:"dimensionValues"`
			MetricValues    []struct{ Value string } `json:"metricValues"`
		} `json:"rows"`
	}
	err := h.post(ctx, gaScope, h.gaURL+h.propertyID+":runReport", map[string]any{
		"dateRanges":    []map[string]string{{"startDate": sinceMonth.Format(time.DateOnly), "endDate": endDate}},
		"dimensions":    []map[string]string{{"name": "yearMonth"}},
		"metrics":       []map[string]string{{"name": "sessions"}, {"name": "screenPageViews"}, {"name": "totalUsers"}, {"name": "activeUsers"}},
		"orderBys":      []map[string]any{{"dimension": map[string]string{"dimensionName": "yearMonth"}}},
		"keepEmptyRows": false,
	}, &payload)
	if err != nil {
		return nil, fmt.Errorf("ga api: %w", err)
	}
	loc := time.UTC
	if payload.Metadata.TimeZone != "" {
		if l, err := time.LoadLocation(payload.Metadata.TimeZone); err == nil {
			loc = l
		} else {
			h.log.Error("unknown GA property time zone; using UTC", "timeZone", payload.Metadata.TimeZone)
		}
	}
	localNow := now.In(loc)
	localToday := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.UTC)
	localCurMonth := time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, time.UTC)

	rows := []GARow{}
	for _, r := range payload.Rows {
		if len(r.DimensionValues) < 1 || len(r.MetricValues) < 4 {
			return nil, fmt.Errorf("ga api: malformed monthly row")
		}
		ym := r.DimensionValues[0].Value
		if len(ym) != 6 {
			return nil, fmt.Errorf("ga api: invalid yearMonth %q", ym)
		}
		t, err := time.Parse("200601", ym)
		if err != nil {
			return nil, fmt.Errorf("ga api: invalid yearMonth %q: %w", ym, err)
		}
		if t.Before(sinceMonth) || t.After(untilMonth) || t.After(localCurMonth) {
			continue
		}
		sessions, err := parseStrictInt(r.MetricValues[0].Value)
		if err != nil {
			return nil, fmt.Errorf("ga api: invalid sessions %q for %s: %w", r.MetricValues[0].Value, ym, err)
		}
		views, err := parseStrictInt(r.MetricValues[1].Value)
		if err != nil {
			return nil, fmt.Errorf("ga api: invalid screenPageViews %q for %s: %w", r.MetricValues[1].Value, ym, err)
		}
		activeUsers, err := parseStrictInt(r.MetricValues[3].Value)
		if err != nil {
			return nil, fmt.Errorf("ga api: invalid activeUsers %q for %s: %w", r.MetricValues[3].Value, ym, err)
		}
		through := monthEnd(t)
		if t.Equal(localCurMonth) {
			through = localToday
		}
		rows = append(rows, GARow{
			Timeslot:        t.Format("2006-01"),
			Sessions:        sessions,
			ScreenPageViews: views,
			ActiveUsers:     activeUsers,
			ThroughDate:     through.Format(time.DateOnly),
		})
	}
	return rows, nil
}

func parseStrictInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty value")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("expected non-negative integer")
	}
	return n, nil
}

// gaReport queries GA4. With instants, it asks for the surrounding UTC dates (a day of margin
// covers any time zone) and keeps the hours starting in [since, until), or the local dates
// overlapping it; with dates, it returns every row for those property-local dates.
func (h *Handler) gaReport(ctx context.Context, interval string, since, until time.Time, instants bool) ([]GARow, error) {
	startDate, endDate := since, until
	if instants {
		startDate, endDate = since.UTC().AddDate(0, 0, -1), until.UTC().AddDate(0, 0, 1)
	}
	dims := []map[string]string{{"name": "date"}}
	layout := "20060102"
	if interval == "hour" {
		dims = append(dims, map[string]string{"name": "hour"})
		layout = "20060102 15"
	}
	var payload struct {
		Metadata struct {
			TimeZone string `json:"timeZone"`
		} `json:"metadata"`
		Rows []struct {
			DimensionValues []struct{ Value string } `json:"dimensionValues"`
			MetricValues    []struct{ Value string } `json:"metricValues"`
		} `json:"rows"`
	}
	err := h.post(ctx, gaScope, h.gaURL+h.propertyID+":runReport", map[string]any{
		"dateRanges":    []map[string]string{{"startDate": startDate.Format(time.DateOnly), "endDate": endDate.Format(time.DateOnly)}},
		"dimensions":    dims,
		"metrics":       []map[string]string{{"name": "sessions"}, {"name": "screenPageViews"}, {"name": "totalUsers"}, {"name": "activeUsers"}},
		"keepEmptyRows": true,
	}, &payload)
	if err != nil {
		return nil, fmt.Errorf("ga api: %w", err)
	}
	loc := time.UTC
	if payload.Metadata.TimeZone != "" {
		if l, err := time.LoadLocation(payload.Metadata.TimeZone); err == nil {
			loc = l
		} else {
			h.log.Error("unknown GA property time zone; using UTC", "timeZone", payload.Metadata.TimeZone)
		}
	}
	rows := []GARow{}
	for _, r := range payload.Rows {
		if len(r.DimensionValues) < 1 || len(r.MetricValues) < 4 {
			continue
		}
		parts := make([]string, len(r.DimensionValues))
		for i, d := range r.DimensionValues {
			parts[i] = d.Value
		}
		t, err := time.ParseInLocation(layout, strings.Join(parts, " "), loc)
		if err != nil {
			continue
		}
		if instants {
			end := t.Add(time.Hour)
			if interval == "day" {
				end = t.AddDate(0, 0, 1)
			}
			if interval == "hour" && (t.Before(since) || !t.Before(until)) || interval == "day" && (!t.Before(until) || !end.After(since)) {
				continue
			}
		}
		timeslot := t.Format(time.DateOnly)
		if interval == "hour" {
			timeslot = t.UTC().Format(time.RFC3339)
		}
		rows = append(rows, GARow{
			Timeslot:        timeslot,
			Sessions:        atoi(r.MetricValues[0].Value),
			ScreenPageViews: atoi(r.MetricValues[1].Value),
			ActiveUsers:     atoi(r.MetricValues[3].Value),
		})
	}
	return rows, nil
}

func (h *Handler) gscQuery(ctx context.Context, interval string, since, until time.Time) ([]GSCRow, error) {
	body := map[string]any{"startDate": since.Format(time.DateOnly), "endDate": until.Format(time.DateOnly), "rowLimit": 25000}
	if interval == "hour" {
		body["dimensions"] = []string{"hour"}
		body["dataState"] = "hourly_all"
	} else {
		body["dimensions"] = []string{"date"}
	}
	var payload struct {
		Rows []struct {
			Keys        []string `json:"keys"`
			Clicks      float64  `json:"clicks"`
			Impressions float64  `json:"impressions"`
			CTR         float64  `json:"ctr"`
			Position    float64  `json:"position"`
		} `json:"rows"`
	}
	if err := h.post(ctx, gscScope, h.gscURL+url.PathEscape(h.siteURL)+"/searchAnalytics/query", body, &payload); err != nil {
		return nil, fmt.Errorf("gsc api: %w", err)
	}
	rows := []GSCRow{}
	for _, r := range payload.Rows {
		if len(r.Keys) < 1 {
			continue
		}
		var timeslot string
		if interval == "hour" {
			t, ok := parseGSCHour(r.Keys[0])
			if !ok {
				continue
			}
			timeslot = t.UTC().Format(time.RFC3339)
		} else {
			if len(r.Keys[0]) != 10 {
				continue
			}
			timeslot = r.Keys[0]
		}
		rows = append(rows, GSCRow{
			Timeslot:    timeslot,
			Clicks:      int(r.Clicks),
			Impressions: int(r.Impressions),
			CTR:         round4(r.CTR * 100),
			Position:    round4(r.Position),
		})
	}
	return rows, nil
}

// parseGSCHour reads Search Console's hour key (local Pacific time) and truncates it to the hour.
func parseGSCHour(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02 15", "2006-01-02T15", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, gscLoc); err == nil {
			return t.In(gscLoc).Truncate(time.Hour), true
		}
	}
	return time.Time{}, false
}

// apiError is a non-2xx response from a Google API.
type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s", e.status, e.body) }

func (h *Handler) post(ctx context.Context, scope, endpoint string, body, out any) error {
	raw, _ := json.Marshal(body)
	return h.do(ctx, http.MethodPost, scope, endpoint, bytes.NewReader(raw), out)
}

func (h *Handler) get(ctx context.Context, scope, endpoint string, out any) error {
	return h.do(ctx, http.MethodGet, scope, endpoint, nil, out)
}

func (h *Handler) do(ctx context.Context, method, scope, endpoint string, body io.Reader, out any) error {
	token, err := h.tokens.token(ctx, scope)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &apiError{status: resp.StatusCode, body: string(b)}
	}
	return json.Unmarshal(b, out)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// round4 matches zengine's former rounding (half up at the 4th decimal).
func round4(v float64) float64 {
	return float64(int(v*10000+0.5)) / 10000
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
