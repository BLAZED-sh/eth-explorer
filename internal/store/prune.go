package store

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"gorm.io/gorm"

	"github.com/fipso/blazed-explorer/internal/models"
)

const (
	pruneInterval     = 5 * time.Minute
	pruneBatch        = 1000
	snapshotRetention = 7 * 24 * time.Hour
)

// RunPruner deletes rows past retention every pruneInterval. Pruning often in
// small batches keeps each write transaction (and so the WAL and the page
// cache it drags in) small; the WAL file itself is capped by the
// journal_size_limit pragma set in Open.
func (s *Store) RunPruner(ctx context.Context, txRetention time.Duration) {
	t := time.NewTicker(pruneInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			n, err := s.pruneOnce(ctx, now.Add(-txRetention), now.Add(-snapshotRetention))
			if err != nil && ctx.Err() == nil {
				log.Error().Err(err).Int64("txs_deleted", n).Msg("prune failed")
				continue
			}
			if n > 0 {
				log.Info().Int64("txs_deleted", n).Msg("pruned old rows")
			}
		}
	}
}

// pruneOnce deletes txs and blocks older than txCut and snapshots older than
// snapCut. Txs go in pruneBatch-sized deletes, each its own command on the
// writer, so ingest writes interleave between batches instead of stalling
// behind one huge transaction. The delete matches every status so SQLite can
// walk idx_status_seen; first_seen alone has no index and would mean a full
// table scan.
func (s *Store) pruneOnce(ctx context.Context, txCut, snapCut time.Time) (int64, error) {
	var total int64
	for {
		var n int64
		err := s.run(ctx, func(db *gorm.DB) error {
			res := db.Exec(`DELETE FROM txs WHERE rowid IN (
				SELECT rowid FROM txs WHERE status IN ? AND first_seen < ? LIMIT ?)`,
				models.AllStatuses, txCut, pruneBatch)
			n = res.RowsAffected
			return res.Error
		})
		total += n
		if err != nil {
			return total, err
		}
		if n < pruneBatch {
			break
		}
	}

	err := s.run(ctx, func(db *gorm.DB) error {
		if err := db.Where("at < ?", snapCut).Delete(&models.MempoolSnapshot{}).Error; err != nil {
			return err
		}
		return db.Where("timestamp < ?", txCut).Delete(&models.Block{}).Error
	})
	return total, err
}

// run executes fn on the writer goroutine and waits for its result.
func (s *Store) run(ctx context.Context, fn func(db *gorm.DB) error) error {
	done := make(chan error, 1)
	s.Enqueue(func(db *gorm.DB) error {
		done <- fn(db)
		return nil
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
