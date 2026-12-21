package engine

import (
	"context"
	"slices"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// core holds the dependencies and database helpers shared by the engine parts.
type core struct{ d Deps }

func (c *core) withTx(ctx context.Context, s domain.Session, fn func(domain.Tx) error) error {
	sctx, err := c.d.DB.WithRLS(ctx, s)
	if err != nil {
		return err
	}
	tx, err := c.d.DB.Begin(sctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	return tx.Commit(ctx)
}

func (c *core) query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	var rows []map[string]any
	err := c.withTx(ctx, serviceSession, func(tx domain.Tx) (err error) {
		rows, err = tx.Query(ctx, sql, args...)
		return err
	})
	return rows, err
}

// WithTopicLock runs fn in one service tx holding every topic lock, taken in hash order.
func (c *core) WithTopicLock(ctx context.Context, topics []TopicKey, fn func(tx domain.Tx) error) error {
	keys := make([]string, 0, len(topics))
	for _, k := range topics {
		keys = append(keys, lockKey(k))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	return c.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		if len(keys) > 0 {
			if _, err := tx.Exec(ctx, sqlLockTopics, keys); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

func (c *core) loadSub(ctx context.Context, conn, topic string) (*subRow, error) {
	rows, err := c.query(ctx, sqlGetSub, conn, topic)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r, err := parseSubRow(rows[0])
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *core) SubFor(ctx context.Context, conn, topic string) (*Sub, error) {
	row, err := c.loadSub(ctx, conn, topic)
	if err != nil || row == nil {
		return nil, err
	}
	return &row.Sub, nil
}

func (c *core) execCount(ctx context.Context, sql string, args ...any) (n int64, err error) {
	err = c.withTx(ctx, serviceSession, func(tx domain.Tx) (err error) {
		n, err = tx.Exec(ctx, sql, args...)
		return err
	})
	return n, err
}

func (c *core) realtimeConfig() *domain.Realtime {
	if c.d.Config == nil {
		return nil
	}
	if c := c.d.Config(); c != nil {
		return c.Realtime
	}
	return nil
}

func (c *core) limits() realtime.Limits {
	l, _ := realtime.Effective(c.realtimeConfig().EffectiveLimits(), c.d.Caps)
	return l
}
