package cloudflare

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// crawlerRowLimit is the GraphQL page size; a full page means rows were cut off.
const crawlerRowLimit = 10000

// CrawlerBots are the names Bot returns, in display order.
var CrawlerBots = []string{"google", "bing", "naver", "yandex", "apple", "other"}

// CrawlerCount is the number of requests one search engine crawler got with one edge status in
// one hour.
type CrawlerCount struct {
	Timeslot string `json:"timeslot"`
	Bot      string `json:"bot"`
	Status   int    `json:"status"`
	Requests int64  `json:"requests"`
}

type crawlerResponse struct {
	Status string         `json:"status"`
	Result []CrawlerCount `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// serveCrawlers answers GET /crawlers?since=<RFC3339>&until=<RFC3339> (until exclusive).
func (h *Handler) serveCrawlers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err1 := time.Parse(time.RFC3339, q.Get("since"))
	until, err2 := time.Parse(time.RFC3339, q.Get("until"))
	if err1 != nil || err2 != nil || !since.Before(until) {
		writeJSON(w, http.StatusBadRequest, crawlerResponse{Status: "error", Error: "needs RFC3339 since < until"})
		return
	}
	counts, err := h.Crawlers(r.Context(), since, until)
	if err != nil {
		h.log.Error("cloudflare crawlers failed", "err", err)
		writeJSON(w, http.StatusBadGateway, crawlerResponse{Status: "error", Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, crawlerResponse{Status: "ok", Result: counts})
}

// Crawlers counts requests from Cloudflare-verified search engine crawlers per hour, bot and
// edge response status, querying in windows of at most 24 hours.
func (h *Handler) Crawlers(ctx context.Context, since, until time.Time) ([]CrawlerCount, error) {
	sums := map[CrawlerCount]int64{}
	for start := since; start.Before(until); start = start.Add(24 * time.Hour) {
		end := start.Add(24 * time.Hour)
		if end.After(until) {
			end = until
		}
		rows, err := h.post(ctx, crawlerQuery, map[string]any{
			"zoneTag": h.zoneID,
			"since":   start.UTC().Format(time.RFC3339),
			"until":   end.UTC().Format(time.RFC3339),
		})
		if err != nil {
			return nil, err
		}
		if len(rows) >= crawlerRowLimit {
			return nil, fmt.Errorf("cloudflare crawlers: %d rows for %s..%s, narrow the range", len(rows), start.Format(time.RFC3339), end.Format(time.RFC3339))
		}
		for _, row := range rows {
			dims, _ := row["dimensions"].(map[string]any)
			slot, _ := dims["timeslot"].(string)
			ua, _ := dims["userAgent"].(string)
			status, _ := dims["edgeResponseStatus"].(float64)
			count, _ := row["count"].(float64)
			t, err := time.Parse(time.RFC3339, slot)
			if err != nil {
				continue
			}
			key := CrawlerCount{Timeslot: t.UTC().Format(time.RFC3339), Bot: Bot(ua), Status: int(status)}
			sums[key] += int64(count)
		}
	}
	out := make([]CrawlerCount, 0, len(sums))
	for k, v := range sums {
		k.Requests = v
		out = append(out, k)
	}
	order := map[string]int{}
	for i, b := range CrawlerBots {
		order[b] = i
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Timeslot != b.Timeslot {
			return a.Timeslot < b.Timeslot
		}
		if a.Bot != b.Bot {
			return order[a.Bot] < order[b.Bot]
		}
		return a.Status < b.Status
	})
	return out, nil
}

// Bot names the search engine of a verified crawler's User-Agent.
func Bot(userAgent string) string {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, "google"):
		return "google"
	case strings.Contains(ua, "bingbot"), strings.Contains(ua, "bingpreview"), strings.Contains(ua, "adidxbot"), strings.Contains(ua, "msnbot"):
		return "bing"
	case strings.Contains(ua, "yeti"), strings.Contains(ua, "naver"):
		return "naver"
	case strings.Contains(ua, "yandex"):
		return "yandex"
	case strings.Contains(ua, "applebot"):
		return "apple"
	default:
		return "other"
	}
}

const crawlerQuery = `query GetCrawlers($zoneTag: string, $since: Time, $until: Time) {
  viewer {
    zones(filter: { zoneTag: $zoneTag }) {
      zones: httpRequestsAdaptiveGroups(limit: 10000, filter: { datetime_geq: $since, datetime_lt: $until, verifiedBotCategory: "Search Engine Crawler" }) {
        count
        dimensions { timeslot: datetimeHour userAgent edgeResponseStatus }
      }
    }
  }
}`
