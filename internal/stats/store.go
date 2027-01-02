package stats

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"bob/internal/config"
)

const (
	slotLayout = "2006-01-02 15:04:05"
	lockName   = "bob.stats"
	batchRows  = 500
)

var schema = []string{
	"CREATE TABLE IF NOT EXISTS metric_10m (metric VARCHAR(64) NOT NULL, slot DATETIME NOT NULL, value DOUBLE NULL, PRIMARY KEY (metric, slot), INDEX idx_slot (slot)) CHARACTER SET ascii",
	"CREATE TABLE IF NOT EXISTS metric_hourly (metric VARCHAR(64) NOT NULL, slot DATETIME NOT NULL, value DOUBLE NULL, PRIMARY KEY (metric, slot), INDEX idx_slot (slot)) CHARACTER SET ascii",
	"CREATE TABLE IF NOT EXISTS metric_daily (metric VARCHAR(64) NOT NULL, day DATE NOT NULL, value DOUBLE NOT NULL, hours TINYINT NOT NULL, PRIMARY KEY (metric, day), INDEX idx_day (day)) CHARACTER SET ascii",
	"CREATE TABLE IF NOT EXISTS collect_status (step VARCHAR(8) NOT NULL, metric VARCHAR(64) NOT NULL, last_success DATETIME NULL, last_slot DATETIME NULL, last_error_at DATETIME NULL, last_error VARCHAR(255) NULL, PRIMARY KEY (step, metric)) CHARACTER SET utf8mb4",
}

// openDB prepares the pool; it connects when first used, so bob starts without the database.
func openDB(c config.MySQLConfig) (*sql.DB, error) {
	m := mysql.NewConfig()
	m.Net, m.Addr, m.DBName, m.User, m.Passwd = "tcp", c.Addr, c.Database, c.User, c.Password
	m.ParseTime, m.Loc = true, time.UTC
	m.Timeout, m.ReadTimeout, m.WriteTimeout = 5*time.Second, 30*time.Second, 30*time.Second
	connector, err := mysql.NewConnector(m)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// have lists the collected slots per series since start.
func have(ctx context.Context, q querier, table string, start time.Time) (map[string]map[int64]bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT metric, slot FROM "+table+" WHERE slot >= ?", start.Format(slotLayout))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]map[int64]bool{}
	for rows.Next() {
		var metric string
		var slot time.Time
		if err := rows.Scan(&metric, &slot); err != nil {
			return nil, err
		}
		if out[metric] == nil {
			out[metric] = map[int64]bool{}
		}
		out[metric][slot.Unix()] = true
	}
	return out, rows.Err()
}

func hourlyPoints(ctx context.Context, q querier, since time.Time) ([]point, error) {
	rows, err := q.QueryContext(ctx, "SELECT metric, slot, value FROM metric_hourly WHERE slot >= ? AND value IS NOT NULL", since.Format(slotLayout))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []point
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.metric, &p.slot, &p.value); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// upsert writes rows of columns, where keys identify a row and the others are replaced.
func upsert(ctx context.Context, e execer, table string, columns []string, keys int, rows [][]any) error {
	updates := make([]string, 0, len(columns)-keys)
	for _, c := range columns[keys:] {
		updates = append(updates, fmt.Sprintf("%s = VALUES(%s)", c, c))
	}
	mark := "(" + strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",") + ")"
	for len(rows) > 0 {
		n := min(len(rows), batchRows)
		args := make([]any, 0, n*len(columns))
		for _, r := range rows[:n] {
			args = append(args, r...)
		}
		query := fmt.Sprintf("INSERT INTO %s (%s) VALUES %s ON DUPLICATE KEY UPDATE %s", table, strings.Join(columns, ", "),
			strings.TrimSuffix(strings.Repeat(mark+",", n), ","), strings.Join(updates, ", "))
		if _, err := e.ExecContext(ctx, query, args...); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}
