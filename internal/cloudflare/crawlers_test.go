package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBot(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)": "google",
		"Mozilla/5.0 (Linux; Android 6.0.1; Nexus 5X) (compatible; Googlebot/2.1)": "google",
		"Googlebot-Image/1.0": "google",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm)": "bing",
		"Mozilla/5.0 (compatible; Yeti/1.1; +https://naver.me/spd)":                                                     "naver",
		"Mozilla/5.0 (compatible; YandexBot/3.0; +http://yandex.com/bots)":                                              "yandex",
		"Mozilla/5.0 (Macintosh) AppleWebKit/605.1.15 (KHTML, like Gecko) Applebot/0.1":                                 "apple",
		"LinkupBot/1.0": "other",
	}
	for ua, want := range cases {
		if got := Bot(ua); got != want {
			t.Errorf("Bot(%q) = %q, want %q", ua, got, want)
		}
	}
}

const crawlerSample = `{"data":{"viewer":{"zones":[{"zones":[
 {"count":5,"dimensions":{"timeslot":"2026-12-06T08:00:00Z","userAgent":"Mozilla/5.0 (compatible; Googlebot/2.1)","edgeResponseStatus":200}},
 {"count":2,"dimensions":{"timeslot":"2026-12-06T08:00:00Z","userAgent":"Googlebot-Image/1.0","edgeResponseStatus":200}},
 {"count":3,"dimensions":{"timeslot":"2026-12-06T08:00:00Z","userAgent":"Mozilla/5.0 (compatible; bingbot/2.0)","edgeResponseStatus":403}},
 {"count":1,"dimensions":{"timeslot":"2026-12-06T07:00:00Z","userAgent":"Mozilla/5.0 (compatible; Yeti/1.1)","edgeResponseStatus":503}}
]}]}}}`

func TestServeHTTP_Crawlers(t *testing.T) {
	var calls []call
	h := fakeCloudflare(t, crawlerSample, &calls)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/crawlers?since=2026-12-05T07:00:00Z&until=2026-12-06T09:00:00Z", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2 (24h windows)", len(calls))
	}
	if calls[0].variables["since"] != "2026-12-05T07:00:00Z" || calls[0].variables["until"] != "2026-12-06T07:00:00Z" || calls[1].variables["until"] != "2026-12-06T09:00:00Z" {
		t.Fatalf("windows = %+v", calls)
	}
	var body struct {
		Status string         `json:"status"`
		Result []CrawlerCount `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Both windows return the same fake rows, so each count is doubled.
	want := []CrawlerCount{
		{Timeslot: "2026-12-06T07:00:00Z", Bot: "naver", Status: 503, Requests: 2},
		{Timeslot: "2026-12-06T08:00:00Z", Bot: "google", Status: 200, Requests: 14},
		{Timeslot: "2026-12-06T08:00:00Z", Bot: "bing", Status: 403, Requests: 6},
	}
	if len(body.Result) != len(want) {
		t.Fatalf("result = %+v", body.Result)
	}
	for i := range want {
		if body.Result[i] != want[i] {
			t.Errorf("result[%d] = %+v, want %+v", i, body.Result[i], want[i])
		}
	}
}

func TestServeHTTP_CrawlersBadRange(t *testing.T) {
	var calls []call
	h := fakeCloudflare(t, crawlerSample, &calls)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/crawlers?since=2026-12-06T09:00:00Z&until=2026-12-06T08:00:00Z", nil))
	if rec.Code != http.StatusBadRequest || len(calls) != 0 {
		t.Fatalf("code=%d calls=%d", rec.Code, len(calls))
	}
}
