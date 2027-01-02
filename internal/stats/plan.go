package stats

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"bob/internal/config"
	"bob/internal/metrics"
)

// step is one resolution that is collected.
type step struct {
	name  string
	table string
	width time.Duration
	// delay leaves time for the last samples of a slot to arrive.
	delay time.Duration
	// window is how far back missing slots are filled. The metrics store keeps three days, and the
	// queries look back an hour.
	window time.Duration
	keep   time.Duration
}

var steps = []step{
	{name: "10m", table: "metric_10m", width: 10 * time.Minute, delay: time.Minute, window: 48 * time.Hour, keep: 7 * 24 * time.Hour},
	{name: "1h", table: "metric_hourly", width: time.Hour, delay: 5 * time.Minute, window: 70 * time.Hour, keep: 2 * 365 * 24 * time.Hour},
}

// end is the last slot that can be collected at now.
func (s step) end(now time.Time) time.Time {
	return now.UTC().Add(-s.delay).Truncate(s.width)
}

// slots lists the slots to have at now, newest first.
func (s step) slots(now time.Time) []time.Time {
	end := s.end(now)
	var out []time.Time
	for t := end; t.After(end.Add(-s.window)); t = t.Add(-s.width) {
		out = append(out, t)
	}
	return out
}

// seriesDef is one stored series and how its days are computed.
type seriesDef struct {
	name  string
	at    string
	daily string
	group string
}

// unit is stored together: one metric, or a breakdown with its base. A failed query stores nothing of it.
type unit struct {
	name      string
	stored    []string
	since     time.Time
	docker    bool
	queries   map[string][]string // step name: query names
	breakdown *config.StatsBreakdown
}

func plan(cfg config.StatsConfig) ([]unit, []seriesDef) {
	query := func(name, stepName string) string {
		if m := cfg.Metrics[name]; stepName == "10m" && m.TenMin != "" {
			return m.TenMin
		}
		return name
	}
	newUnit := func(names ...string) unit {
		u := unit{name: names[0], queries: map[string][]string{}}
		for _, name := range names {
			if since, err := time.Parse(time.RFC3339, cfg.Metrics[name].Since); err == nil && since.After(u.since) {
				u.since = since
			}
			for _, s := range steps {
				u.queries[s.name] = append(u.queries[s.name], query(name, s.name))
			}
		}
		return u
	}
	def := func(stored, name string) seriesDef {
		m := cfg.Metrics[name]
		return seriesDef{name: stored, at: m.At, daily: m.Daily, group: m.Group}
	}

	var units []unit
	var series []seriesDef
	inBreakdown := map[string]bool{}
	for i := range cfg.Breakdowns {
		b := &cfg.Breakdowns[i]
		names := append([]string{b.Base}, b.Metrics...)
		u := newUnit(names...)
		u.breakdown = b
		for _, name := range names {
			inBreakdown[name] = true
			for _, v := range b.Values {
				u.stored = append(u.stored, name+"_"+v)
				series = append(series, def(name+"_"+v, name))
			}
		}
		units = append(units, u)
	}
	for name, m := range cfg.Metrics {
		if inBreakdown[name] {
			continue
		}
		u := newUnit(name)
		u.stored = []string{name}
		u.docker = m.Source == config.SourceDocker
		units = append(units, u)
		series = append(series, def(name, name))
	}
	slices.SortFunc(units, func(a, b unit) int { return strings.Compare(a.name, b.name) })
	slices.SortFunc(series, func(a, b seriesDef) int { return strings.Compare(a.name, b.name) })
	return units, series
}

// values turns the query results of a unit, in the order of its queries, into its stored values. A nil
// value was asked for but not measured.
func (u unit) values(results [][]metrics.Sample) map[string]*float64 {
	out := make(map[string]*float64, len(u.stored))
	for _, name := range u.stored {
		out[name] = nil
	}
	if u.breakdown == nil {
		out[u.stored[0]] = total(results[0])
		return out
	}
	// Without any base count the interval was not collected, and a counted value without its series in
	// another metric is a failed measurement: neither may be stored as zeros.
	base := byLabel(results[0], u.breakdown.Label)
	if t := total(results[0]); t == nil || *t <= 0 {
		return out
	}
	parts := make([]map[string]float64, len(results))
	for i, samples := range results {
		parts[i] = byLabel(samples, u.breakdown.Label)
		for _, v := range u.breakdown.Values {
			if _, ok := parts[i][v]; !ok && base[v] > 0 {
				return out
			}
		}
	}
	for i, part := range parts {
		for j, v := range u.breakdown.Values {
			x := part[v]
			out[u.stored[i*len(u.breakdown.Values)+j]] = &x
		}
	}
	return out
}

func total(samples []metrics.Sample) *float64 {
	if len(samples) == 0 {
		return nil
	}
	sum := 0.0
	for _, s := range samples {
		sum += s.Value
	}
	return &sum
}

func byLabel(samples []metrics.Sample, label string) map[string]float64 {
	out := map[string]float64{}
	for _, s := range samples {
		out[s.Labels[label]] += s.Value
	}
	return out
}

// stepByName returns the table of a step, its time column, and the longest period one request may read.
func stepByName(name string) (string, string, time.Duration, error) {
	const day = 24 * time.Hour
	switch name {
	case "10m":
		return "metric_10m", "slot", 8 * day, nil
	case "1h":
		return "metric_hourly", "slot", 100 * day, nil
	case "1d":
		return "metric_daily", "day", 3700 * day, nil
	}
	return "", "", 0, fmt.Errorf("step must be 10m, 1h or 1d")
}
