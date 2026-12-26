package store

import (
	"context"
	"database/sql"
)

// UsageKey names one monthly counter.
type UsageKey struct {
	Backend string
	Period  string // YYYY-MM of the cycle's first day
	Metric  string // a request pool name, or requests_total / egress_bytes / ingress_bytes
}

// LoadUsage returns the stored counters for each backend's current period.
func (s *Store) LoadUsage(ctx context.Context, periods map[string]string) (map[UsageKey]int64, error) {
	out := map[UsageKey]int64{}
	for backend, period := range periods {
		rows, err := s.db.QueryContext(ctx, `SELECT metric, amount FROM usage_counters WHERE backend = ? AND period = ?`, backend, period)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var m string
			var n int64
			if err := rows.Scan(&m, &n); err != nil {
				rows.Close()
				return nil, err
			}
			out[UsageKey{backend, period, m}] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AddUsage adds deltas to the stored counters in one transaction.
func (s *Store) AddUsage(ctx context.Context, deltas map[UsageKey]int64) error {
	if len(deltas) == 0 {
		return nil
	}
	q := `INSERT INTO usage_counters (backend, period, metric, amount) VALUES (?, ?, ?, ?)
		ON CONFLICT (backend, period, metric) DO UPDATE SET amount = amount + excluded.amount`
	if s.d == MySQL {
		q = `INSERT INTO usage_counters (backend, period, metric, amount) VALUES (?, ?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE amount = usage_counters.amount + new.amount`
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for k, n := range deltas {
			if n == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, q, k.Backend, k.Period, k.Metric, n); err != nil {
				return err
			}
		}
		return nil
	})
}
