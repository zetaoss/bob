package stats

import (
	"math"
	"slices"
	"time"

	"bob/internal/config"
)

// point is one stored hourly value.
type point struct {
	metric string
	slot   time.Time
	value  float64
}

type dailyRow struct {
	metric string
	day    time.Time
	value  float64
	hours  int
}

// dayOf is the UTC day a slot belongs to. An interval value covers the hour that ends at its slot, so
// the one at 00:00 belongs to the day before.
func dayOf(at string, slot time.Time) time.Time {
	if at == config.AtInterval {
		slot = slot.Add(-time.Hour)
	}
	return slot.UTC().Truncate(24 * time.Hour)
}

// aggregateDaily computes the days from first on. Metrics of a group only count hours in which the
// whole group has a value, so that they all cover the same hours.
func aggregateDaily(points []point, series []seriesDef, first time.Time) []dailyRow {
	defs := make(map[string]seriesDef, len(series))
	groupSize := map[string]int{}
	for _, d := range series {
		defs[d.name] = d
		if d.group != "" {
			groupSize[d.group]++
		}
	}
	type groupHour struct {
		group string
		slot  int64
	}
	seen := map[groupHour]int{}
	for _, p := range points {
		if g := defs[p.metric].group; g != "" {
			seen[groupHour{g, p.slot.Unix()}]++
		}
	}
	type key struct {
		metric string
		day    time.Time
	}
	values := map[key][]float64{}
	for _, p := range points {
		d, ok := defs[p.metric]
		if !ok {
			continue
		}
		if d.group != "" && seen[groupHour{d.group, p.slot.Unix()}] < groupSize[d.group] {
			continue
		}
		day := dayOf(d.at, p.slot)
		if day.Before(first) {
			continue
		}
		k := key{p.metric, day}
		values[k] = append(values[k], p.value)
	}
	rows := make([]dailyRow, 0, len(values))
	for k, v := range values {
		rows = append(rows, dailyRow{metric: k.metric, day: k.day, value: reduce(defs[k.metric].daily, v), hours: len(v)})
	}
	return rows
}

func reduce(rule string, values []float64) float64 {
	switch rule {
	case config.DailySum, config.DailyMean:
		total := 0.0
		for _, v := range values {
			total += v
		}
		if rule == config.DailyMean {
			return total / float64(len(values))
		}
		return total
	case config.DailyMax:
		return slices.Max(values)
	}
	sorted := slices.Sorted(slices.Values(values))
	n := len(sorted)
	m := (sorted[(n-1)/2] + sorted[n/2]) / 2
	if rule == config.DailyMedianInt {
		return math.Floor(m + 0.5)
	}
	return m
}
