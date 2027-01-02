package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"bob/internal/config"
	"bob/internal/metrics"
)

var base = time.Date(2027, 1, 3, 2, 6, 0, 0, time.UTC)

// fakeProm answers every query with 1, except what a test sets, and counts the queries.
type fakeProm struct {
	mu      sync.Mutex
	queries map[string]int
	answer  map[string]func(at time.Time) ([]metrics.Sample, error)
}

func (f *fakeProm) query(_ context.Context, names []string, at time.Time) (map[string][]metrics.Sample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := names[0]
	f.queries[name]++
	if fn := f.answer[name]; fn != nil {
		samples, err := fn(at)
		return map[string][]metrics.Sample{name: samples}, err
	}
	return map[string][]metrics.Sample{name: {{Value: 1}}}, nil
}

func (f *fakeProm) total() int {
	n := 0
	for _, c := range f.queries {
		n += c
	}
	return n
}

// testDB gives an empty database on TEST_MYSQL_ADDR (root without a password), or skips the test.
func testDB(t *testing.T) config.MySQLConfig {
	t.Helper()
	addr := os.Getenv("TEST_MYSQL_ADDR")
	if addr == "" {
		t.Skip("TEST_MYSQL_ADDR is not set")
	}
	cfg := config.MySQLConfig{Addr: addr, User: "root", Database: ""}
	admin, err := openDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	cfg.Database = fmt.Sprintf("bob_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + cfg.Database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db, err := openDB(config.MySQLConfig{Addr: addr, User: "root"})
		if err == nil {
			_, _ = db.Exec("DROP DATABASE " + cfg.Database)
			_ = db.Close()
		}
	})
	return cfg
}

func newCollector(t *testing.T, mysql config.MySQLConfig, m map[string]config.StatsMetric) (*Collector, *fakeProm) {
	t.Helper()
	prom := &fakeProm{queries: map[string]int{}, answer: map[string]func(time.Time) ([]metrics.Sample, error){}}
	c, err := New(config.StatsConfig{MySQL: mysql, Metrics: m}, prom.query, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return base }
	t.Cleanup(func() { _ = c.db.Close() })
	return c, prom
}

func tick(t *testing.T, c *Collector) {
	t.Helper()
	if err := c.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func tickUntilIdle(t *testing.T, c *Collector) int {
	t.Helper()
	for n := range 100 {
		if c.idle(c.now()) {
			return n
		}
		tick(t, c)
	}
	t.Fatal("still not idle")
	return 0
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var gauge = config.StatsMetric{At: config.AtSnapshot, Daily: config.DailyMedian}

func TestBackfillAsksOnceEvenForEmptyResults(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge, "rare": gauge})
	prom.answer["rare"] = func(time.Time) ([]metrics.Sample, error) { return nil, nil }

	tick(t, c)
	if got, want := prom.total(), 2*2*slotsPerTick; got != want {
		t.Fatalf("first tick ran %d queries, want %d", got, want)
	}
	tickUntilIdle(t, c)
	want := 48*6 + 70
	if prom.queries["rare"] != want || prom.queries["up"] != want {
		t.Fatalf("queries = %v, want %d each", prom.queries, want)
	}
	if n := count(t, c.db, "SELECT COUNT(*) FROM metric_hourly WHERE metric='rare' AND value IS NULL"); n != 70 {
		t.Errorf("empty hours stored = %d, want 70", n)
	}

	restarted, prom2 := newCollector(t, config.MySQLConfig{}, map[string]config.StatsMetric{"up": gauge, "rare": gauge})
	restarted.db = c.db
	tickUntilIdle(t, restarted)
	if prom2.total() != 0 {
		t.Errorf("a restart asked %d queries again", prom2.total())
	}
	c.now = func() time.Time { return base.Add(10 * time.Minute) }
	tickUntilIdle(t, c)
	if got := prom.queries["rare"]; got != want+1 {
		t.Errorf("one new slot took %d queries", got-want)
	}
}

func TestFailedMetricRestsAndOthersAreKept(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge, "bad": gauge})
	broken := true
	prom.answer["bad"] = func(time.Time) ([]metrics.Sample, error) {
		if broken {
			return nil, errors.New("boom")
		}
		return []metrics.Sample{{Value: 2}}, nil
	}
	tick(t, c)
	if n := count(t, c.db, "SELECT COUNT(*) FROM metric_hourly WHERE metric='up'"); n != slotsPerTick {
		t.Errorf("good metric has %d hours, want %d", n, slotsPerTick)
	}
	if n := count(t, c.db, "SELECT COUNT(*) FROM metric_hourly WHERE metric='bad'"); n != 0 {
		t.Errorf("failed metric has %d rows, want none", n)
	}
	if n := count(t, c.db, "SELECT COUNT(*) FROM collect_status WHERE metric='bad' AND last_error='boom' AND last_success IS NULL"); n != 2 {
		t.Errorf("failure status rows = %d, want 2", n)
	}
	before := prom.queries["bad"]
	for range 10 {
		tick(t, c)
	}
	if prom.queries["bad"] != before {
		t.Errorf("a resting metric was asked %d more times", prom.queries["bad"]-before)
	}
	broken = false
	c.now = func() time.Time { return base.Add(retryAfter) }
	tickUntilIdle(t, c)
	if n := count(t, c.db, "SELECT COUNT(*) FROM metric_hourly WHERE metric='bad' AND value=2"); n != 70 {
		t.Errorf("recovered hours = %d, want 70", n)
	}
}

func TestOutageStopsTheTick(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"a": gauge, "b": gauge})
	down := func(time.Time) ([]metrics.Sample, error) { return nil, errors.New("down") }
	prom.answer["a"], prom.answer["b"] = down, down
	tick(t, c)
	if prom.total() != 4 {
		t.Errorf("an outage took %d queries, want one per metric and step", prom.total())
	}
}

func TestDaysAreRecomputedAfterARestart(t *testing.T) {
	m := map[string]config.StatsMetric{"reqs": {At: config.AtInterval, Daily: config.DailySum}}
	c, _ := newCollector(t, testDB(t), m)
	tickUntilIdle(t, c)
	if _, err := c.db.Exec("DELETE FROM metric_daily"); err != nil {
		t.Fatal(err)
	}
	restarted, _ := newCollector(t, config.MySQLConfig{}, m)
	restarted.db = c.db
	tick(t, restarted)
	var value float64
	var hours int
	if err := c.db.QueryRow("SELECT value, hours FROM metric_daily WHERE metric='reqs' AND day='2027-01-02'").Scan(&value, &hours); err != nil {
		t.Fatal(err)
	}
	if value != 24 || hours != 24 {
		t.Errorf("day = %v over %d hours, want 24 over 24", value, hours)
	}
}

func TestOnlyOneBobCollects(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge})
	conn, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "DO GET_LOCK(?, 0)", lockName); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if prom.total() != 0 {
		t.Error("collected while another bob held the lock")
	}
	if _, err := conn.ExecContext(context.Background(), "DO RELEASE_LOCK(?)", lockName); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	tick(t, c)
	if prom.total() == 0 {
		t.Error("did not collect after the lock was released")
	}
	var free int
	if err := c.db.QueryRow("SELECT IS_FREE_LOCK(?)", lockName).Scan(&free); err != nil || free != 1 {
		t.Errorf("lock still held after a tick (free=%d, err=%v)", free, err)
	}
}

func TestPruneKeepsTwoYearsOfHours(t *testing.T) {
	c, _ := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge})
	tick(t, c)
	for table, slot := range map[string]time.Time{"metric_10m": base.AddDate(0, 0, -8), "metric_hourly": base.AddDate(0, 0, -731)} {
		if _, err := c.db.Exec("INSERT INTO "+table+" VALUES ('old', ?, 1), ('kept', ?, 1)", slot.Format(slotLayout), slot.AddDate(0, 0, 2).Format(slotLayout)); err != nil {
			t.Fatal(err)
		}
	}
	c.lastDaily = time.Time{}
	tick(t, c)
	for _, table := range []string{"metric_10m", "metric_hourly"} {
		if old, kept := count(t, c.db, "SELECT COUNT(*) FROM "+table+" WHERE metric='old'"), count(t, c.db, "SELECT COUNT(*) FROM "+table+" WHERE metric='kept'"); old != 0 || kept != 1 {
			t.Errorf("%s: old=%d kept=%d, want 0 and 1", table, old, kept)
		}
	}
}

func TestDockerSizeIsOnlyReadForTheCurrentSlot(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge, "disk": {At: config.AtSnapshot, Daily: config.DailyMedian, Source: config.SourceDocker}})
	reads := 0
	c.docker = func(context.Context) (float64, error) { reads++; return 42, nil }
	tickUntilIdle(t, c)
	if reads != 2 || prom.queries["disk"] != 0 {
		t.Errorf("reads = %d, queries = %d, want 2 and 0", reads, prom.queries["disk"])
	}
}

func get(t *testing.T, c *Collector, url string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	c.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return w.Code, body
}

func TestSeriesLeavesOutUnmeasured(t *testing.T) {
	c, prom := newCollector(t, testDB(t), map[string]config.StatsMetric{"up": gauge, "gap": gauge})
	hole := time.Date(2027, 1, 3, 1, 0, 0, 0, time.UTC)
	prom.answer["gap"] = func(at time.Time) ([]metrics.Sample, error) {
		if at.Equal(hole) {
			return nil, nil
		}
		return []metrics.Sample{{Value: 0}}, nil
	}
	tickUntilIdle(t, c)
	code, body := get(t, c, "/series?step=1h&since=2027-01-03T00:00:00Z&until=2027-01-03T02:00:00Z")
	gap := body["result"].(map[string]any)["gap"].(map[string]any)
	if code != 200 || len(gap) != 2 || gap["2027-01-03T00:00:00Z"] != 0.0 {
		t.Errorf("code %d, gap %v: want a stored 0 and no value at the hole", code, gap)
	}
	code, body = get(t, c, "/series?step=1d&since=2027-01-02&until=2027-01-03&name=up")
	result := body["result"].(map[string]any)
	if code != 200 || len(result) != 1 || result["up"].(map[string]any)["2027-01-02"] != 1.0 {
		t.Errorf("daily: %d %v", code, body)
	}
	for _, bad := range []string{"/series?step=5m", "/series?step=1h&since=x&until=y", "/series?step=1d&since=2027-01-03&until=2027-01-02", "/series?step=1d&since=2027-01-02&until=2027-01-03&name=nope",
		"/series?step=10m&since=2027-01-01T00:00:00Z&until=2027-01-10T00:00:00Z", "/series?step=1h&since=2026-01-01T00:00:00Z&until=2027-01-01T00:00:00Z", "/series?step=1d&since=2000-01-01&until=2027-01-01"} {
		if code, _ := get(t, c, bad); code != 400 {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}
	if code, body := get(t, c, "/status"); code != 200 || len(body["result"].([]any)) != 4 {
		t.Errorf("status: %d %v", code, body)
	}
}

func TestWithoutDatabase(t *testing.T) {
	c, prom := newCollector(t, config.MySQLConfig{Addr: "127.0.0.1:1", Database: "x", User: "x", Password: "x"}, map[string]config.StatsMetric{"up": gauge})
	if err := c.tick(context.Background()); err == nil || prom.total() != 0 {
		t.Errorf("err = %v, queries = %d: want an error before any query", err, prom.total())
	}
	if code, _ := get(t, c, "/series?step=1d&since=2027-01-02&until=2027-01-03"); code != 503 {
		t.Errorf("series = %d, want 503", code)
	}
}

func TestAggregateDaily(t *testing.T) {
	day := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	hours := func(metric string, from int, values ...float64) []point {
		var out []point
		for i, v := range values {
			out = append(out, point{metric, day.Add(time.Duration(from+i) * time.Hour), v})
		}
		return out
	}
	series := []seriesDef{
		{name: "mem", at: config.AtSnapshot, daily: config.DailyMedian},
		{name: "pods", at: config.AtSnapshot, daily: config.DailyMedianInt},
		{name: "reqs", at: config.AtInterval, daily: config.DailySum},
		{name: "peak", at: config.AtInterval, daily: config.DailyMax},
		{name: "cpu", at: config.AtInterval, daily: config.DailyMean, group: "php"},
		{name: "cpu_actual", at: config.AtInterval, daily: config.DailyMean, group: "php"},
	}
	points := slices.Concat(
		hours("mem", 0, 4, 1, 2, 3), hours("pods", 0, 12, 13),
		// 00:00 belongs to the day before, and 24:00 to this day.
		hours("reqs", 0, 100), hours("reqs", 1, 5), hours("reqs", 24, 7),
		hours("peak", 0, 99), hours("peak", 1, 3, 8, 2),
		// Only hour 2 has both.
		hours("cpu", 1, 10, 20), hours("cpu_actual", 2, 30, 50),
		hours("unknown", 1, 1),
	)
	got := map[string]dailyRow{}
	for _, r := range aggregateDaily(points, series, day) {
		got[r.metric+r.day.Format(" 01-02")] = r
	}
	want := map[string]struct {
		value float64
		hours int
	}{"mem 01-02": {2.5, 4}, "pods 01-02": {13, 2}, "reqs 01-02": {12, 2}, "peak 01-02": {8, 3}, "cpu 01-02": {20, 1}, "cpu_actual 01-02": {30, 1}}
	if len(got) != len(want) {
		t.Errorf("rows = %v", got)
	}
	for k, w := range want {
		if got[k].value != w.value || got[k].hours != w.hours {
			t.Errorf("%s = %v over %d, want %v over %d", k, got[k].value, got[k].hours, w.value, w.hours)
		}
	}
}

func TestBreakdown(t *testing.T) {
	units, series := plan(config.StatsConfig{
		Metrics: map[string]config.StatsMetric{
			"reqs":  {At: config.AtInterval, Daily: config.DailyMean, TenMin: "reqs_10m"},
			"cpu":   {At: config.AtInterval, Daily: config.DailyMean, TenMin: "cpu_10m"},
			"alone": {At: config.AtSnapshot, Daily: config.DailyMax, Since: "2027-01-03T00:00:00Z"},
		},
		Breakdowns: []config.StatsBreakdown{{Label: "kind", Values: []string{"get", "post"}, Base: "reqs", Metrics: []string{"cpu"}}},
	})
	if len(units) != 2 || len(series) != 5 {
		t.Fatalf("units %d, series %d", len(units), len(series))
	}
	alone, u := units[0], units[1]
	if alone.missing(nil, time.Date(2027, 1, 2, 23, 0, 0, 0, time.UTC)) || !alone.missing(nil, time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC)) {
		t.Error("since is not the first slot asked for")
	}
	if !slices.Equal(u.queries["10m"], []string{"reqs_10m", "cpu_10m"}) || !slices.Equal(u.queries["1h"], []string{"reqs", "cpu"}) {
		t.Errorf("queries = %v", u.queries)
	}
	kind := func(k string, v float64) metrics.Sample {
		return metrics.Sample{Labels: map[string]string{"kind": k}, Value: v}
	}
	for name, tc := range map[string]struct {
		reqs, cpu []metrics.Sample
		measured  bool
	}{
		"both kinds":            {[]metrics.Sample{kind("get", 3), kind("post", 1)}, []metrics.Sample{kind("get", 2), kind("post", 0)}, true},
		"a kind without counts": {[]metrics.Sample{kind("get", 3)}, []metrics.Sample{kind("get", 2)}, true},
		"no counts":             {nil, []metrics.Sample{kind("get", 2)}, false},
		"all counts zero":       {[]metrics.Sample{kind("get", 0)}, []metrics.Sample{kind("get", 2)}, false},
		"counted without cpu":   {[]metrics.Sample{kind("get", 3), kind("post", 1)}, []metrics.Sample{kind("get", 2)}, false},
	} {
		got := u.values([][]metrics.Sample{tc.reqs, tc.cpu})
		if len(got) != 4 {
			t.Errorf("%s: %d values", name, len(got))
		}
		for k, v := range got {
			if (v != nil) != tc.measured {
				t.Errorf("%s: %s measured = %v, want %v", name, k, v != nil, tc.measured)
			}
		}
	}
}

func TestDockerSize(t *testing.T) {
	body, status := `{"docker_system_size":1234}`, http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/runbox/docker" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	read := dockerSize(srv.URL + "/")
	if got, err := read(context.Background()); err != nil || got != 1234 {
		t.Errorf("size = %v, %v", got, err)
	}
	body = `{"disk_usage_error":"timeout"}`
	if _, err := read(context.Background()); err == nil {
		t.Error("a missing size must be an error, not 0")
	}
	body, status = `{}`, http.StatusBadGateway
	if _, err := read(context.Background()); err == nil {
		t.Error("a failed request must be an error")
	}
}
