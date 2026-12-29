// Package cloudflare reads zone analytics from the Cloudflare GraphQL API (moved from zengine's
// stat task) and returns them per timeslot as text values, the form zengine stores.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"bob/internal/config"
)

const graphqlURL = "https://api.cloudflare.com/client/v4/graphql"

// MetricNames are the analytics values returned for each timeslot.
var MetricNames = []string{
	"uniq_uniques",
	"sum_requests", "sum_pageViews", "sum_bytes", "sum_cachedBytes", "sum_cachedRequests",
	"sum_encryptedBytes", "sum_encryptedRequests", "sum_threats",
	"sum_browserMap", "sum_contentTypeMap", "sum_clientSSLMap", "sum_countryMap",
	"sum_ipClassMap", "sum_responseStatusMap", "sum_threatPathingMap",
}

// Group is one timeslot: a date (YYYY-MM-DD) for day, an RFC3339 datetime for hour,
// or a month (YYYY-MM) for month (with ThroughDate set to the last date included in the query).
type Group struct {
	Timeslot    string            `json:"timeslot"`
	ThroughDate string            `json:"through_date,omitempty"`
	Metrics     map[string]string `json:"metrics"`
}

type Handler struct {
	token      string
	zoneID     string
	graphqlURL string
	client     *http.Client
	now        func() time.Time
	log        *slog.Logger
}

func NewHandler(cfg config.CloudflareConfig, log *slog.Logger) *Handler {
	return &Handler{token: cfg.APIToken, zoneID: cfg.ZoneID, graphqlURL: graphqlURL, client: &http.Client{Timeout: 20 * time.Second}, now: time.Now, log: log}
}

func (h *Handler) utcNow() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}

type response struct {
	Status string  `json:"status"`
	Result []Group `json:"result,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// ServeHTTP answers GET /analytics?interval=hour&since=<RFC3339>&until=<RFC3339>,
// GET /analytics?interval=day&since=<YYYY-MM-DD>&until=<YYYY-MM-DD> (until exclusive),
// and GET /analytics?interval=month&since=<YYYY-MM>&until=<YYYY-MM> (both inclusive, UTC).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/analytics" && r.URL.Path != "/crawlers" {
		writeJSON(w, http.StatusNotFound, response{Status: "error", Error: "not found"})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, response{Status: "error", Error: "method not allowed"})
		return
	}
	if r.URL.Path == "/crawlers" {
		h.serveCrawlers(w, r)
		return
	}
	q := r.URL.Query()
	var groups []Group
	var err error
	switch q.Get("interval") {
	case "hour":
		since, err1 := time.Parse(time.RFC3339, q.Get("since"))
		until, err2 := time.Parse(time.RFC3339, q.Get("until"))
		if err1 != nil || err2 != nil || !since.Before(until) {
			writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: "hour needs RFC3339 since < until"})
			return
		}
		groups, err = h.Hourly(r.Context(), since, until)
	case "day":
		since, err1 := time.Parse(time.DateOnly, q.Get("since"))
		until, err2 := time.Parse(time.DateOnly, q.Get("until"))
		if err1 != nil || err2 != nil || !since.Before(until) {
			writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: "day needs YYYY-MM-DD since < until"})
			return
		}
		groups, err = h.Daily(r.Context(), since, until)
	case "month":
		since, err1 := parseMonth(q.Get("since"))
		until, err2 := parseMonth(q.Get("until"))
		if err1 != nil || err2 != nil || until.Before(since) {
			writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: "month needs YYYY-MM since <= until"})
			return
		}
		groups, err = h.Monthly(r.Context(), since, until)
	default:
		writeJSON(w, http.StatusBadRequest, response{Status: "error", Error: "interval must be hour, day or month"})
		return
	}
	if err != nil {
		h.log.Error("cloudflare analytics failed", "err", err)
		writeJSON(w, http.StatusBadGateway, response{Status: "error", Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, response{Status: "ok", Result: groups})
}

// Hourly queries hourly groups in windows of at most 24 hours.
func (h *Handler) Hourly(ctx context.Context, since, until time.Time) ([]Group, error) {
	var out []Group
	for start := since; start.Before(until); start = start.Add(24 * time.Hour) {
		end := start.Add(24 * time.Hour)
		if end.After(until) {
			end = until
		}
		groups, err := h.query(ctx, hourlyQuery, start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		out = append(out, groups...)
	}
	return out, nil
}

// Daily queries daily groups for dates in [since, until).
func (h *Handler) Daily(ctx context.Context, since, until time.Time) ([]Group, error) {
	return h.query(ctx, dailyQuery, since.Format(time.DateOnly), until.Format(time.DateOnly))
}

func parseMonth(raw string) (time.Time, error) {
	if len(raw) != 7 {
		return time.Time{}, fmt.Errorf("invalid month %q", raw)
	}
	return time.Parse("2006-01", raw)
}

// Monthly queries dimensionless monthly totals and unique IPs for each UTC month in [sinceMonth, untilMonth] inclusive.
// Past months cover [YYYY-MM-01, next-month-01); the current UTC month covers [YYYY-MM-01, tomorrow UTC)
// with through_date set to today UTC. Future months are skipped.
func (h *Handler) Monthly(ctx context.Context, sinceMonth, untilMonth time.Time) ([]Group, error) {
	now := h.utcNow()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	curMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := []Group{}
	for m := sinceMonth; !m.After(untilMonth) && !m.After(curMonth); m = m.AddDate(0, 1, 0) {
		endExcl := m.AddDate(0, 1, 0)
		through := endExcl.AddDate(0, 0, -1)
		if m.Equal(curMonth) {
			through = today
			endExcl = today.AddDate(0, 0, 1)
		}
		g, ok, err := h.queryMonth(ctx, m, endExcl, through)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, g)
		}
	}
	return out, nil
}

func (h *Handler) queryMonth(ctx context.Context, start, endExcl, through time.Time) (Group, bool, error) {
	rows, err := h.post(ctx, monthlyQuery, map[string]any{
		"zoneTag": h.zoneID,
		"since":   start.Format(time.DateOnly),
		"until":   endExcl.Format(time.DateOnly),
	})
	if err != nil {
		return Group{}, false, err
	}
	if len(rows) == 0 {
		return Group{}, false, nil
	}
	if len(rows) > 1 {
		return Group{}, false, fmt.Errorf("cloudflare monthly query for %s returned %d rows, want <= 1", start.Format("2006-01"), len(rows))
	}
	metrics := make(map[string]string, 6)
	for group, names := range map[string][]string{
		"uniq": {"uniques"},
		"sum":  {"requests", "pageViews", "bytes", "cachedRequests", "cachedBytes"},
	} {
		obj, _ := rows[0][group].(map[string]any)
		for _, name := range names {
			raw, ok := obj[name].(json.Number)
			if !ok {
				return Group{}, false, fmt.Errorf("cloudflare monthly: missing or invalid %s.%s", group, name)
			}
			n, err := strconv.ParseUint(raw.String(), 10, 64)
			if err != nil {
				return Group{}, false, fmt.Errorf("cloudflare monthly %s.%s: %w", group, name, err)
			}
			metrics[group+"_"+name] = strconv.FormatUint(n, 10)
		}
	}
	return Group{
		Timeslot:    start.Format("2006-01"),
		ThroughDate: through.Format(time.DateOnly),
		Metrics:     metrics,
	}, true, nil
}

func (h *Handler) query(ctx context.Context, query, since, until string) ([]Group, error) {
	rows, err := h.post(ctx, query, map[string]any{"zoneTag": h.zoneID, "since": since, "until": until})
	if err != nil {
		return nil, err
	}
	groups := []Group{}
	for _, g := range rows {
		dims, _ := g["dimensions"].(map[string]any)
		timeslot, _ := dims["timeslot"].(string)
		if timeslot == "" {
			continue
		}
		groups = append(groups, Group{Timeslot: timeslot, Metrics: metrics(g)})
	}
	return groups, nil
}

// post runs a GraphQL query and returns the rows aliased "zones" of the first zone.
func (h *Handler) post(ctx context.Context, query string, variables map[string]any) ([]map[string]any, error) {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": variables})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("cloudflare api failed: %d %s", resp.StatusCode, string(raw))
	}
	var payload struct {
		Errors []any `json:"errors"`
		Data   struct {
			Viewer struct {
				Zones []struct {
					Zones []map[string]any `json:"zones"`
				} `json:"zones"`
			} `json:"viewer"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if query == monthlyQuery {
		dec.UseNumber()
	}
	if err := dec.Decode(&payload); err != nil {
		return nil, err
	}
	if len(payload.Errors) > 0 {
		return nil, fmt.Errorf("cloudflare graphql returned errors: %+v", payload.Errors)
	}
	if len(payload.Data.Viewer.Zones) == 0 {
		return nil, nil
	}
	return payload.Data.Viewer.Zones[0].Zones, nil
}

// metrics flattens one group the way zengine stored it: numbers as fmt %v of the decoded JSON
// value, maps as JSON text; a section missing from the response leaves its names out.
func metrics(group map[string]any) map[string]string {
	out := map[string]string{}
	if uniq, ok := group["uniq"].(map[string]any); ok {
		out["uniq_uniques"] = text(uniq["uniques"])
	}
	if sum, ok := group["sum"].(map[string]any); ok {
		for _, name := range MetricNames[1:] {
			out[name] = text(sum[name[len("sum_"):]])
		}
	}
	return out
}

func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return "[]"
		}
		return string(b)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

const monthlyQuery = `query GetZoneMonthlyUniques($zoneTag: string, $since: string, $until: string) {
  viewer {
    zones(filter: { zoneTag: $zoneTag }) {
      zones: httpRequests1dGroups(limit: 10, filter: { date_geq: $since, date_lt: $until }) {
        sum { requests pageViews bytes cachedRequests cachedBytes }
        uniq { uniques }
      }
    }
  }
}`

const dailyQuery = `query GetZoneAnalytics($zoneTag: string, $since: string, $until: string) {
  viewer {
    zones(filter: { zoneTag: $zoneTag }) {
      zones: httpRequests1dGroups(orderBy: [date_ASC], limit: 10000, filter: { date_geq: $since, date_lt: $until }) {
        dimensions { timeslot: date }
        uniq { uniques }
        sum {
          browserMap { pageViews key: uaBrowserFamily }
          bytes cachedBytes cachedRequests encryptedBytes encryptedRequests pageViews requests threats
          contentTypeMap { bytes requests key: edgeResponseContentTypeName }
          clientSSLMap { requests key: clientSSLProtocol }
          countryMap { bytes requests threats key: clientCountryName }
          ipClassMap { requests key: ipType }
          responseStatusMap { requests key: edgeResponseStatus }
          threatPathingMap { requests key: threatPathingName }
        }
      }
    }
  }
}`

const hourlyQuery = `query GetZoneAnalytics($zoneTag: string, $since: string, $until: string) {
  viewer {
    zones(filter: { zoneTag: $zoneTag }) {
      zones: httpRequests1hGroups(orderBy: [datetime_ASC], limit: 10000, filter: { datetime_geq: $since, datetime_lt: $until }) {
        dimensions { timeslot: datetime }
        uniq { uniques }
        sum {
          browserMap { pageViews key: uaBrowserFamily }
          bytes cachedBytes cachedRequests encryptedBytes encryptedRequests pageViews requests threats
          contentTypeMap { bytes requests key: edgeResponseContentTypeName }
          clientSSLMap { requests key: clientSSLProtocol }
          countryMap { bytes requests threats key: clientCountryName }
          ipClassMap { requests key: ipType }
          responseStatusMap { requests key: edgeResponseStatus }
          threatPathingMap { requests key: threatPathingName }
        }
      }
    }
  }
}`
