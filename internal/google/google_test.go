package google

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bob/internal/config"
)

type fake struct {
	tokens   int
	lastBody map[string]any
	lastPath string
	paths    []string
	// bodies answers requests whose escaped path and query equal the key; status, if set, is sent instead.
	bodies map[string]string
	status int
}

func newTestHandler(t *testing.T, gaBody, gscBody string) (*Handler, *fake) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	f := &fake{bodies: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			f.tokens++
			if r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || strings.Count(r.FormValue("assertion"), ".") != 2 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at","expires_in":3600}`)
		default:
			if r.Header.Get("Authorization") != "Bearer at" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.lastPath = r.URL.EscapedPath()
			f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
			_ = json.NewDecoder(r.Body).Decode(&f.lastBody)
			if f.status != 0 {
				w.WriteHeader(f.status)
				_, _ = io.WriteString(w, `{"error":{"code":429}}`)
				return
			}
			if body, ok := f.bodies[r.URL.RequestURI()]; ok {
				_, _ = io.WriteString(w, body)
			} else if strings.Contains(r.URL.Path, ":runReport") {
				_, _ = io.WriteString(w, gaBody)
			} else {
				_, _ = io.WriteString(w, gscBody)
			}
		}
	}))
	t.Cleanup(srv.Close)
	sa, _ := json.Marshal(map[string]string{"client_email": "bot@example.iam", "private_key": pemKey, "token_uri": srv.URL + "/token"})
	h, err := NewHandler(config.GoogleConfig{ServiceAccount: string(sa), GAPropertyID: "123", GSCSiteURL: "sc-domain:example.com"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h.gaURL = srv.URL + "/ga/"
	h.gscURL = srv.URL + "/gsc/"
	h.inspectURL = srv.URL + "/inspect"
	return h, f
}

func get(t *testing.T, h http.Handler, target string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestGA(t *testing.T) {
	ga := `{"rows":[{"dimensionValues":[{"value":"20261009"},{"value":"07"}],"metricValues":[{"value":"5"},{"value":"9"},{"value":"4"},{"value":"3"}]}]}`
	h, f := newTestHandler(t, ga, "")

	code, body := get(t, h.GA(), "/report?interval=hour&since=2026-10-08&until=2026-10-09")
	if code != http.StatusOK || body != `{"status":"ok","result":[{"timeslot":"2026-10-09T07:00:00Z","sessions":5,"screen_page_views":9,"active_users":3}]}` {
		t.Fatalf("code=%d body=%s", code, body)
	}
	if f.lastPath != "/ga/123:runReport" || len(f.lastBody["dimensions"].([]any)) != 2 {
		t.Errorf("path=%s body=%v", f.lastPath, f.lastBody)
	}

	daily := `{"rows":[{"dimensionValues":[{"value":"20261008"}],"metricValues":[{"value":"1"},{"value":"2"},{"value":"3"},{"value":"4"}]}]}`
	h2, _ := newTestHandler(t, daily, "")
	if code, body := get(t, h2.GA(), "/report?interval=day&since=2026-10-01&until=2026-10-08"); code != http.StatusOK || !strings.Contains(body, `"timeslot":"2026-10-08","sessions":1,"screen_page_views":2,"active_users":4`) {
		t.Errorf("daily: code=%d body=%s", code, body)
	}
	_, _ = get(t, h.GA(), "/report?interval=day&since=2026-10-01&until=2026-10-08")
	if f.tokens != 1 {
		t.Errorf("access token should be reused, requested %d times", f.tokens)
	}
}

func TestGAPropertyTimeZone(t *testing.T) {
	// GA reports KST dates/hours; 2026-10-09 07:00 KST is 2026-10-08 22:00 UTC.
	ga := `{"metadata":{"timeZone":"Asia/Seoul"},"rows":[
	 {"dimensionValues":[{"value":"20261009"},{"value":"06"}],"metricValues":[{"value":"1"},{"value":"1"},{"value":"1"},{"value":"1"}]},
	 {"dimensionValues":[{"value":"20261009"},{"value":"07"}],"metricValues":[{"value":"2"},{"value":"2"},{"value":"2"},{"value":"2"}]},
	 {"dimensionValues":[{"value":"20261009"},{"value":"08"}],"metricValues":[{"value":"3"},{"value":"3"},{"value":"3"},{"value":"3"}]}]}`
	h, f := newTestHandler(t, ga, "")

	code, body := get(t, h.GA(), "/report?interval=hour&since=2026-10-08T22:00:00Z&until=2026-10-08T23:00:00Z")
	if code != http.StatusOK || body != `{"status":"ok","result":[{"timeslot":"2026-10-08T22:00:00Z","sessions":2,"screen_page_views":2,"active_users":2}]}` {
		t.Fatalf("instants: code=%d body=%s", code, body)
	}
	ranges := f.lastBody["dateRanges"].([]any)[0].(map[string]any)
	if ranges["startDate"] != "2026-10-07" || ranges["endDate"] != "2026-10-09" {
		t.Errorf("date range with margin = %v", ranges)
	}

	code, body = get(t, h.GA(), "/report?interval=hour&since=2026-10-09&until=2026-10-09")
	if code != http.StatusOK || !strings.Contains(body, `"timeslot":"2026-10-08T21:00:00Z"`) || !strings.Contains(body, `"timeslot":"2026-10-08T23:00:00Z"`) {
		t.Errorf("dates: code=%d body=%s", code, body)
	}

	days := `{"metadata":{"timeZone":"Asia/Seoul"},"rows":[
	 {"dimensionValues":[{"value":"20261007"}],"metricValues":[{"value":"1"},{"value":"1"},{"value":"1"},{"value":"1"}]},
	 {"dimensionValues":[{"value":"20261008"}],"metricValues":[{"value":"2"},{"value":"2"},{"value":"2"},{"value":"2"}]},
	 {"dimensionValues":[{"value":"20261009"}],"metricValues":[{"value":"3"},{"value":"3"},{"value":"3"},{"value":"3"}]}]}`
	h2, _ := newTestHandler(t, days, "")
	// [2026-10-07T20:00Z, 2026-10-08T12:00Z) is 10-08 05:00 to 21:00 KST: only the 10-08 date overlaps.
	code, body = get(t, h2.GA(), "/report?interval=day&since=2026-10-07T20:00:00Z&until=2026-10-08T12:00:00Z")
	if code != http.StatusOK || body != `{"status":"ok","result":[{"timeslot":"2026-10-08","sessions":2,"screen_page_views":2,"active_users":2}]}` {
		t.Errorf("day instants: code=%d body=%s", code, body)
	}
	if code, _ := get(t, h2.GA(), "/report?interval=day&since=2026-10-08T12:00:00Z&until=2026-10-07T20:00:00Z"); code != http.StatusBadRequest {
		t.Errorf("reversed instants: code=%d", code)
	}
}

func TestGSC(t *testing.T) {
	gsc := `{"rows":[{"keys":["2026-10-09T00:00:00-07:00"],"clicks":12,"impressions":340,"ctr":0.0352941176,"position":7.123456}]}`
	h, f := newTestHandler(t, "", gsc)

	code, body := get(t, h.GSC(), "/query?interval=hour&since=2026-10-08&until=2026-10-09")
	if code != http.StatusOK || body != `{"status":"ok","result":[{"timeslot":"2026-10-09T07:00:00Z","clicks":12,"impressions":340,"ctr":3.5294,"position":7.1235}]}` {
		t.Fatalf("code=%d body=%s", code, body)
	}
	if f.lastPath != "/gsc/sc-domain:example.com/searchAnalytics/query" || f.lastBody["dataState"] != "hourly_all" {
		t.Errorf("path=%s body=%v", f.lastPath, f.lastBody)
	}
}

func TestGAMonthly(t *testing.T) {
	// 2026-12-29T16:00Z is 2026-12-30 01:00 KST.
	ga := `{"metadata":{"timeZone":"Asia/Seoul"},"rows":[
	 {"dimensionValues":[{"value":"202610"}],"metricValues":[{"value":"106207"},{"value":"127043"},{"value":"103891"}]},
	 {"dimensionValues":[{"value":"202611"}],"metricValues":[{"value":"0"},{"value":"0"},{"value":"0"}]},
	 {"dimensionValues":[{"value":"202612"}],"metricValues":[{"value":"201420"},{"value":"227010"},{"value":"199697"}]}]}`
	h, f := newTestHandler(t, ga, "")
	h.now = func() time.Time { return time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC) }

	code, body := get(t, h.GA(), "/report?interval=month&since=2026-10&until=2026-12")
	want := `{"status":"ok","result":[` +
		`{"timeslot":"2026-10","sessions":106207,"screen_page_views":127043,"active_users":103891,"through_date":"2026-10-31"},` +
		`{"timeslot":"2026-11","sessions":0,"screen_page_views":0,"active_users":0,"through_date":"2026-11-30"},` +
		`{"timeslot":"2026-12","sessions":201420,"screen_page_views":227010,"active_users":199697,"through_date":"2026-12-30"}]}`
	if code != http.StatusOK || body != want {
		t.Fatalf("code=%d\ngot =%s\nwant=%s", code, body, want)
	}
	ranges := f.lastBody["dateRanges"].([]any)[0].(map[string]any)
	if ranges["startDate"] != "2026-10-01" || ranges["endDate"] != "today" {
		t.Errorf("dateRanges=%v", ranges)
	}
	dims := f.lastBody["dimensions"].([]any)
	if len(dims) != 1 || dims[0].(map[string]any)["name"] != "yearMonth" {
		t.Errorf("dimensions=%v", dims)
	}

	// Strict parsing: empty/malformed metric value returns 502 instead of 0.
	hBad, _ := newTestHandler(t, `{"metadata":{"timeZone":"Asia/Seoul"},"rows":[{"dimensionValues":[{"value":"202610"}],"metricValues":[{"value":""},{"value":"1"},{"value":"1"}]}]}`, "")
	hBad.now = h.now
	if code, _ := get(t, hBad.GA(), "/report?interval=month&since=2026-10&until=2026-10"); code != http.StatusBadGateway {
		t.Errorf("empty metric: code=%d, want 502", code)
	}

	// Empty rows stay empty (no fabricated zeros).
	hEmpty, _ := newTestHandler(t, `{"metadata":{"timeZone":"Asia/Seoul"},"rows":[]}`, "")
	hEmpty.now = h.now
	if code, body := get(t, hEmpty.GA(), "/report?interval=month&since=2026-10&until=2026-10"); code != http.StatusOK || body != `{"status":"ok","result":[]}` {
		t.Errorf("empty rows: code=%d body=%s", code, body)
	}

	h.now = func() time.Time { return time.Date(2026, 12, 31, 14, 59, 0, 0, time.UTC) }
	if code, body := get(t, h.GA(), "/report?interval=month&since=2027-01&until=2027-01"); code != 200 || body != `{"status":"ok","result":[]}` {
		t.Fatalf("future month: %d %s", code, body)
	}
}

func TestBadRequests(t *testing.T) {
	h, _ := newTestHandler(t, "", "")
	for target, want := range map[string]int{
		"/report?interval=week&since=2026-10-01&until=2026-10-02": http.StatusBadRequest,
		"/report?interval=day&since=2026-10-05&until=2026-10-01":  http.StatusBadRequest,
		"/report?interval=month&since=2026-10-01&until=2026-10":   http.StatusBadRequest,
		"/report?interval=month&since=2026-11&until=2026-10":      http.StatusBadRequest,
		"/other": http.StatusNotFound,
	} {
		if code, _ := get(t, h.GA(), target); code != want {
			t.Errorf("%s: code=%d, want %d", target, code, want)
		}
	}
}

func TestGSCSitemaps(t *testing.T) {
	h, f := newTestHandler(t, "", "")
	f.bodies["/gsc/sc-domain:example.com/sitemaps"] = `{"sitemap":[
		{"path":"https://example.com/sitemap/0","lastSubmitted":"2026-12-04T10:00:00Z","isPending":false,"isSitemapsIndex":true,"lastDownloaded":"2026-12-04T11:00:00Z","warnings":"0","errors":"0"}]}`
	f.bodies["/gsc/sc-domain:example.com/sitemaps?sitemapIndex=https%3A%2F%2Fexample.com%2Fsitemap%2F0"] = `{"sitemap":[
		{"path":"https://example.com/sitemap/0/page/0","isPending":true,"isSitemapsIndex":false,"warnings":"1","errors":"2","contents":[{"type":"web","submitted":"1000","indexed":"0"},{"type":"image","submitted":"5"}]}]}`

	code, body := get(t, h.GSC(), "/sitemaps")
	want := `{"status":"ok","result":[` +
		`{"path":"https://example.com/sitemap/0","is_index":true,"is_pending":false,"last_submitted":"2026-12-04T10:00:00Z","last_downloaded":"2026-12-04T11:00:00Z","errors":0,"warnings":0,"submitted":0},` +
		`{"path":"https://example.com/sitemap/0/page/0","parent":"https://example.com/sitemap/0","is_index":false,"is_pending":true,"errors":2,"warnings":1,"submitted":1005}]}`
	if code != http.StatusOK || body != want {
		t.Fatalf("code=%d body=%s", code, body)
	}
}

func TestGSCInspect(t *testing.T) {
	h, f := newTestHandler(t, "", "")
	f.bodies["/inspect"] = `{"inspectionResult":{"inspectionResultLink":"x","indexStatusResult":{
		"verdict":"NEUTRAL","coverageState":"Crawled - currently not indexed","indexingState":"INDEXING_ALLOWED",
		"robotsTxtState":"ALLOWED","pageFetchState":"SUCCESSFUL","lastCrawlTime":"2026-12-01T03:04:05Z",
		"googleCanonical":"https://example.com/A","userCanonical":"https://example.com/A","crawledAs":"MOBILE"}}}`

	code, body := get(t, h.GSC(), "/inspect?url=https%3A%2F%2Fexample.com%2FA")
	want := `{"status":"ok","result":{"url":"https://example.com/A","verdict":"NEUTRAL","coverage_state":"Crawled - currently not indexed",` +
		`"indexing_state":"INDEXING_ALLOWED","robots_txt_state":"ALLOWED","page_fetch_state":"SUCCESSFUL","last_crawl_time":"2026-12-01T03:04:05Z",` +
		`"google_canonical":"https://example.com/A","user_canonical":"https://example.com/A","crawled_as":"MOBILE"}}`
	if code != http.StatusOK || body != want {
		t.Fatalf("code=%d body=%s", code, body)
	}
	if f.lastBody["inspectionUrl"] != "https://example.com/A" || f.lastBody["siteUrl"] != "sc-domain:example.com" {
		t.Errorf("body=%v", f.lastBody)
	}

	f.status = http.StatusTooManyRequests
	if code, _ := get(t, h.GSC(), "/inspect?url=https%3A%2F%2Fexample.com%2FA"); code != http.StatusTooManyRequests {
		t.Errorf("quota exceeded: code=%d, want 429", code)
	}
	f.status = http.StatusInternalServerError
	if code, _ := get(t, h.GSC(), "/inspect?url=https%3A%2F%2Fexample.com%2FA"); code != http.StatusBadGateway {
		t.Errorf("server error: code=%d, want 502", code)
	}
}

func TestGSCBadRequests(t *testing.T) {
	h, f := newTestHandler(t, "", "")
	for target, want := range map[string]int{
		"/inspect":                   http.StatusBadRequest,
		"/inspect?url=example.com/A": http.StatusBadRequest,
		"/inspect?url=ftp%3A%2F%2Fexample.com%2FA":               http.StatusBadRequest,
		"/query?interval=week&since=2026-10-01&until=2026-10-02": http.StatusBadRequest,
		"/query?interval=month&since=2026-10&until=2026-10":      http.StatusBadRequest,
		"/other": http.StatusNotFound,
	} {
		if code, _ := get(t, h.GSC(), target); code != want {
			t.Errorf("%s: code=%d, want %d", target, code, want)
		}
	}
	rec := httptest.NewRecorder()
	h.GSC().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sitemaps", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /sitemaps: code=%d", rec.Code)
	}
	if len(f.paths) != 0 {
		t.Errorf("bad requests reached Google: %v", f.paths)
	}
}
