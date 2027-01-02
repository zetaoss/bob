// Package stats collects named metrics every 10 minutes and every hour into MariaDB, computes days from
// the hours, and serves the stored series.
package stats

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"bob/internal/config"
	"bob/internal/metrics"
)

const (
	tickEvery   = time.Minute
	tickTimeout = 50 * time.Second
	// slotsPerTick and queryLimit keep backfills light on the metrics store.
	slotsPerTick = 10
	queryLimit   = 4
	// retryAfter is how long a metric rests after a failed query.
	retryAfter = 10 * time.Minute
	dailyEvery = time.Hour
	// dailyDays covers every day that the hourly backfill can touch.
	dailyDays = 4
)

type queryFunc func(ctx context.Context, names []string, at time.Time) (map[string][]metrics.Sample, error)

// Collector fills the tables (Run) and serves them (ServeHTTP).
type Collector struct {
	db     *sql.DB
	query  queryFunc
	docker func(context.Context) (float64, error)
	log    *slog.Logger
	now    func() time.Time

	units  []unit
	series []seriesDef

	ready     bool
	settled   map[string]time.Time // step: last slot up to which nothing is left to do
	resting   map[string]time.Time // step/unit: no query before this time
	lastDaily time.Time
}

func New(cfg config.StatsConfig, query queryFunc, log *slog.Logger) (*Collector, error) {
	db, err := openDB(cfg.MySQL)
	if err != nil {
		return nil, err
	}
	c := &Collector{db: db, query: query, docker: dockerSize(cfg.BobURL), log: log, now: time.Now, settled: map[string]time.Time{}, resting: map[string]time.Time{}}
	c.units, c.series = plan(cfg)
	return c, nil
}

// dockerSize asks bob for the disk usage of its Docker daemon.
func dockerSize(bobURL string) func(context.Context) (float64, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	return func(ctx context.Context) (float64, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(bobURL, "/")+"/runbox/docker", nil)
		if err != nil {
			return 0, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Size  *float64 `json:"docker_system_size"`
			Error string   `json:"disk_usage_error"`
		}
		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("bob /runbox/docker: status %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return 0, err
		}
		if body.Size == nil {
			return 0, fmt.Errorf("bob /runbox/docker: no size: %s", body.Error)
		}
		return *body.Size, nil
	}
}

// Names lists the stored series.
func (c *Collector) Names() []string {
	names := make([]string, len(c.series))
	for i, s := range c.series {
		names[i] = s.name
	}
	return names
}

// Run collects until ctx ends. Errors are logged and tried again on the next tick.
func (c *Collector) Run(ctx context.Context) {
	for {
		tickCtx, cancel := context.WithTimeout(ctx, tickTimeout)
		err := c.tick(tickCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			c.log.Error("stats collection failed", "err", err)
		}
		// A few seconds into the minute, so that a slot that just became due is not missed by a tick.
		next := time.Now().Truncate(tickEvery).Add(tickEvery + 3*time.Second)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

func (c *Collector) idle(now time.Time) bool {
	for _, s := range steps {
		if !c.settled[s.name].Equal(s.end(now)) {
			return false
		}
	}
	return now.Sub(c.lastDaily) < dailyEvery
}

// tick fills missing slots and, when hours were written or an hour has passed, recomputes the last days.
// It holds a database lock on the connection it writes with, so that two bobs never collect together.
func (c *Collector) tick(ctx context.Context) error {
	now := c.now().UTC()
	if c.idle(now) {
		return nil
	}
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&locked); err != nil {
		return err
	}
	if locked.Int64 != 1 {
		c.log.Info("stats: another bob is collecting")
		return nil
	}
	defer c.unlock(conn)

	if !c.ready {
		for _, statement := range schema {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		c.ready = true
	}

	var wroteHours bool
	for _, s := range steps {
		wrote, err := c.collect(ctx, conn, s, now)
		if s.width == time.Hour && wrote {
			wroteHours = true
		}
		if err != nil {
			return err
		}
	}
	if !wroteHours && now.Sub(c.lastDaily) < dailyEvery {
		return nil
	}
	if err := c.recompute(ctx, conn, now); err != nil {
		return err
	}
	for _, s := range steps {
		if _, err := conn.ExecContext(ctx, "DELETE FROM "+s.table+" WHERE slot < ?", now.Add(-s.keep).Format(slotLayout)); err != nil {
			return err
		}
	}
	c.lastDaily = now
	return nil
}

// unlock drops the connection when the lock cannot be released, since the lock ends with it.
func (c *Collector) unlock(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "DO RELEASE_LOCK(?)", lockName); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// collect fills up to slotsPerTick slots, newest first.
func (c *Collector) collect(ctx context.Context, conn *sql.Conn, s step, now time.Time) (bool, error) {
	slots := s.slots(now)
	end := slots[0]
	if c.settled[s.name].Equal(end) {
		return false, nil
	}
	stored, err := have(ctx, conn, s.table, slots[len(slots)-1])
	if err != nil {
		return false, err
	}

	filled, wrote, complete := 0, 0, true
	for _, slot := range slots {
		var due []unit
		for _, u := range c.units {
			if !u.missing(stored, slot) || (u.docker && !slot.Equal(end)) {
				continue
			}
			if now.Before(c.resting[s.name+"/"+u.name]) {
				complete = false
				continue
			}
			due = append(due, u)
		}
		if len(due) == 0 {
			continue
		}
		if filled == slotsPerTick {
			complete = false
			break
		}
		filled++
		rows, failed, err := c.fill(ctx, conn, s, slot, end, due, now)
		wrote += rows
		if err != nil {
			return wrote > 0, err
		}
		if failed > 0 {
			complete = false
		}
		if failed == len(due) {
			break
		}
	}
	if complete {
		c.settled[s.name] = end
	}
	if wrote > 0 {
		c.log.Info("stats collected", "step", s.name, "slot", end.Format(time.RFC3339), "slots", filled, "rows", wrote, "complete", complete)
	}
	return wrote > 0, nil
}

func (u unit) missing(stored map[string]map[int64]bool, slot time.Time) bool {
	if slot.Before(u.since) {
		return false
	}
	return slices.ContainsFunc(u.stored, func(name string) bool { return !stored[name][slot.Unix()] })
}

// fill queries the units at a slot and stores those that succeeded.
func (c *Collector) fill(ctx context.Context, conn *sql.Conn, s step, slot, end time.Time, due []unit, now time.Time) (int, int, error) {
	values := make([]map[string]*float64, len(due))
	errs := make([]error, len(due))
	limit := make(chan struct{}, queryLimit)
	var wg sync.WaitGroup
	for i, u := range due {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			values[i], errs[i] = c.measure(ctx, u, s, slot)
		})
	}
	wg.Wait()
	// Queries that the end of the tick cut off say nothing about the metric.
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}

	var rows, succeeded, failed [][]any
	at := now.Format(slotLayout)
	for i, u := range due {
		if errs[i] != nil {
			c.resting[s.name+"/"+u.name] = now.Add(retryAfter)
			c.log.Warn("stats query failed", "step", s.name, "metric", u.name, "slot", slot.Format(time.RFC3339), "err", errs[i])
			text := []rune(errs[i].Error())
			failed = append(failed, []any{s.name, u.name, at, string(text[:min(len(text), 255)])})
			continue
		}
		for _, name := range u.stored {
			rows = append(rows, []any{name, slot.Format(slotLayout), values[i][name]})
		}
		if slot.Equal(end) {
			succeeded = append(succeeded, []any{s.name, u.name, at, slot.Format(slotLayout)})
		}
	}
	if err := upsert(ctx, conn, s.table, []string{"metric", "slot", "value"}, 2, rows); err != nil {
		return 0, len(failed), err
	}
	if err := upsert(ctx, conn, "collect_status", []string{"step", "metric", "last_success", "last_slot"}, 2, succeeded); err != nil {
		return len(rows), len(failed), err
	}
	return len(rows), len(failed), upsert(ctx, conn, "collect_status", []string{"step", "metric", "last_error_at", "last_error"}, 2, failed)
}

func (c *Collector) measure(ctx context.Context, u unit, s step, slot time.Time) (map[string]*float64, error) {
	if u.docker {
		size, err := c.docker(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]*float64{u.stored[0]: &size}, nil
	}
	results := make([][]metrics.Sample, len(u.queries[s.name]))
	for i, name := range u.queries[s.name] {
		got, err := c.query(ctx, []string{name}, slot)
		if err != nil {
			return nil, err
		}
		results[i] = got[name]
	}
	return u.values(results), nil
}

// recompute rewrites the last days from the stored hours.
func (c *Collector) recompute(ctx context.Context, conn *sql.Conn, now time.Time) error {
	first := now.Truncate(24*time.Hour).AddDate(0, 0, -(dailyDays - 1))
	points, err := hourlyPoints(ctx, conn, first)
	if err != nil {
		return err
	}
	var rows [][]any
	for _, r := range aggregateDaily(points, c.series, first) {
		rows = append(rows, []any{r.metric, r.day.Format(time.DateOnly), r.value, r.hours})
	}
	return upsert(ctx, conn, "metric_daily", []string{"metric", "day", "value", "hours"}, 2, rows)
}

// ServeHTTP answers GET /series?step=10m|1h|1d&since=<time>&until=<time>[&name=...] with every stored
// series (or the named ones) as {name: {slot: value}}, leaving out what was not measured, and GET /status.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reply(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "error": "method not allowed"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var result any
	var err error
	switch r.URL.Path {
	case "/series":
		var q seriesQuery
		if q, err = c.parseQuery(r); err != nil {
			reply(w, http.StatusBadRequest, map[string]any{"status": "error", "error": err.Error()})
			return
		}
		result, err = c.readSeries(ctx, q)
	case "/status":
		result, err = c.readStatus(ctx)
	default:
		reply(w, http.StatusNotFound, map[string]any{"status": "error", "error": "unknown path"})
		return
	}
	if err != nil {
		c.log.Error("stats read failed", "path", r.URL.Path, "err", err)
		reply(w, http.StatusServiceUnavailable, map[string]any{"status": "error", "error": "stats database unavailable"})
		return
	}
	reply(w, http.StatusOK, map[string]any{"status": "ok", "result": result})
}

type seriesQuery struct {
	table, column string
	daily         bool
	since, until  string
	names         []string
}

func (c *Collector) parseQuery(r *http.Request) (seriesQuery, error) {
	v := r.URL.Query()
	var q seriesQuery
	var longest time.Duration
	var err error
	if q.table, q.column, longest, err = stepByName(v.Get("step")); err != nil {
		return q, err
	}
	q.daily = v.Get("step") == "1d"
	parse, out := time.RFC3339, slotLayout
	if q.daily {
		parse, out = time.DateOnly, time.DateOnly
	}
	since, err1 := time.Parse(parse, v.Get("since"))
	until, err2 := time.Parse(parse, v.Get("until"))
	if err1 != nil || err2 != nil || until.Before(since) {
		return q, fmt.Errorf("since and until must be %s, in order", parse)
	}
	if until.Sub(since) > longest {
		return q, fmt.Errorf("step %s reads at most %d days", v.Get("step"), int(longest.Hours()/24))
	}
	q.since, q.until = since.UTC().Format(out), until.UTC().Format(out)
	known := c.Names()
	q.names = v["name"]
	for _, name := range q.names {
		if !slices.Contains(known, name) {
			return q, fmt.Errorf("unknown series %q", name)
		}
	}
	if len(q.names) == 0 {
		q.names = known
	}
	return q, nil
}

func (c *Collector) readSeries(ctx context.Context, q seriesQuery) (map[string]map[string]float64, error) {
	out := make(map[string]map[string]float64, len(q.names))
	args := make([]any, 0, len(q.names)+2)
	for _, name := range q.names {
		out[name] = map[string]float64{}
		args = append(args, name)
	}
	if len(args) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := c.db.QueryContext(ctx, fmt.Sprintf("SELECT metric, %[1]s, value FROM %[2]s WHERE metric IN (%[3]s) AND %[1]s BETWEEN ? AND ? AND value IS NOT NULL", q.column, q.table, marks), append(args, q.since, q.until)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	layout := time.RFC3339
	if q.daily {
		layout = time.DateOnly
	}
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.metric, &p.slot, &p.value); err != nil {
			return nil, err
		}
		out[p.metric][p.slot.UTC().Format(layout)] = p.value
	}
	return out, rows.Err()
}

type statusRow struct {
	Step        string     `json:"step"`
	Metric      string     `json:"metric"`
	LastSuccess *time.Time `json:"last_success"`
	LastSlot    *time.Time `json:"last_slot"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	LastError   *string    `json:"last_error,omitempty"`
}

func (c *Collector) readStatus(ctx context.Context) ([]statusRow, error) {
	rows, err := c.db.QueryContext(ctx, "SELECT step, metric, last_success, last_slot, last_error_at, last_error FROM collect_status ORDER BY step, metric")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []statusRow{}
	for rows.Next() {
		var s statusRow
		if err := rows.Scan(&s.Step, &s.Metric, &s.LastSuccess, &s.LastSlot, &s.LastErrorAt, &s.LastError); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func reply(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
