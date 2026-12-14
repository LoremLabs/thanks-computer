package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SweepReport counts what one Sweep pass did.
type SweepReport struct {
	// Objects walked in the object store.
	Scanned int
	// Objects deleted because no live row referenced them.
	Orphans int
	// Tombstoned resource rows hard-deleted past retention.
	Tombstones int64
	// Tombstoned collection rows hard-deleted past retention.
	Collections int64
	// Per-object errors logged and skipped (the pass continues).
	Errors int
	// Bytes the deleted orphans held.
	OrphanBytes int64
	// Ended states (history.go) deleted: past their collection's window,
	// before its past begins, or of a collection that no longer keeps.
	History int64
	// Collections whose past was shortened to fit the byte cap.
	HistoryCut int
	// Collections stamped more than a minute ahead of this node's clock:
	// some node's clock ran fast, and what changes there is in no view of
	// the past until real time catches up.
	Ahead int
}

// Sweep is the drive janitor, idempotent and safe to repeat or to run on
// several nodes at once:
//
//  1. Hard-delete tombstoned resources (and collections) whose deleted_at is
//     older than tombstoneRetention — after that a `list since` consumer can
//     no longer learn of the deletion, which is the window it is given.
//  2. Delete the ended states (history.go) no view can reach: those that
//     ended before their collection's window, those that ended at or before
//     the time its past begins, and those of a collection that is gone or
//     no longer keeps. Then shorten the past of any collection whose held
//     bytes are over the cap. Not tied to tombstone retention: it runs
//     when that is 0 too.
//  3. Walk the object store and delete every object older than grace that
//     no LIVE row and no ended state references: superseded versions after
//     a rewrite in a collection that does not keep, the objects of ended
//     states just deleted, and the leftovers of a put or copy whose index
//     transaction failed.
//
// grace protects an in-flight put (bytes land before the row) and an
// in-flight reader of a version that was just superseded: nothing younger
// than grace is touched. Per-object errors are counted and skipped.
func (s *Store) Sweep(ctx context.Context, grace, tombstoneRetention time.Duration) (SweepReport, error) {
	var rep SweepReport
	now := s.now()

	if tombstoneRetention > 0 {
		cutoff := fmtTime(now.Add(-tombstoneRetention))
		res, err := s.db.ExecContext(ctx, s.rb(`DELETE FROM drive_resources WHERE deleted_at IS NOT NULL AND deleted_at < ?`), cutoff)
		if err != nil {
			return rep, fmt.Errorf("drive: purge tombstones: %w", err)
		}
		rep.Tombstones, _ = res.RowsAffected()
		res, err = s.db.ExecContext(ctx, s.rb(`DELETE FROM drive_collections WHERE deleted_at IS NOT NULL AND deleted_at < ?`), cutoff)
		if err != nil {
			return rep, fmt.Errorf("drive: purge collections: %w", err)
		}
		rep.Collections, _ = res.RowsAffected()
	}

	if err := s.sweepHistory(ctx, now, &rep); err != nil {
		return rep, err
	}

	graceCutoff := now.Add(-grace)
	err := s.objects.List(ctx, "", func(key string, info ObjectInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rep.Scanned++
		if !info.ModTime.IsZero() && info.ModTime.After(graceCutoff) {
			return nil
		}
		var one int
		// ONE statement, so it sees one moment: asked as two, a put that
		// replaced the file between them would have moved its old object
		// from the live row to an ended state, and it would look unheld.
		err := s.db.QueryRowContext(ctx, s.rb(`
			SELECT 1 FROM drive_resources WHERE object_key = ? AND deleted_at IS NULL
			UNION ALL
			SELECT 1 FROM drive_history WHERE object_key = ?
			LIMIT 1`), key, key).Scan(&one)
		switch {
		case err == nil:
			return nil // referenced by a live row, or held by the past
		case errors.Is(err, sql.ErrNoRows):
		default:
			rep.Errors++
			return nil
		}
		if err := s.objects.Delete(ctx, key); err != nil {
			rep.Errors++
			return nil
		}
		rep.Orphans++
		rep.OrphanBytes += info.Size
		return nil
	})
	if err != nil {
		return rep, fmt.Errorf("drive: sweep objects: %w", err)
	}
	return rep, nil
}

// sweepHistory is the pass over drive_history (Sweep, step 2).
func (s *Store) sweepHistory(ctx context.Context, now time.Time, rep *SweepReport) error {
	count := func(res sql.Result, err error, what string) error {
		if err != nil {
			return fmt.Errorf("drive: sweep history (%s): %w", what, err)
		}
		n, _ := res.RowsAffected()
		rep.History += n
		return nil
	}
	// Past the window: one statement per distinct keep (collections share
	// a handful of values), not one per collection.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT keep_seconds FROM drive_collections WHERE deleted_at IS NULL AND keep_seconds > 0`)
	if err != nil {
		return fmt.Errorf("drive: sweep history: %w", err)
	}
	var keeps []int64
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return fmt.Errorf("drive: sweep history: %w", err)
		}
		keeps = append(keeps, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("drive: sweep history: %w", err)
	}
	for _, k := range keeps {
		cutoff := fmtTime(now.Add(-time.Duration(k) * time.Second))
		res, err := s.db.ExecContext(ctx, s.rb(`
			DELETE FROM drive_history WHERE to_at <= ?
			   AND collection_id IN (SELECT id FROM drive_collections WHERE deleted_at IS NULL AND keep_seconds = ?)`), cutoff, k)
		if err := count(res, err, "window"); err != nil {
			return err
		}
	}
	// Ended at or before the time the collection's past begins: no view is
	// allowed that early, so nothing can show them (after a restart of the
	// past, or a cut for the byte cap).
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM drive_history WHERE EXISTS (
			SELECT 1 FROM drive_collections c
			 WHERE c.id = drive_history.collection_id AND c.kept_from <> '' AND drive_history.to_at <= c.kept_from)`)
	if err := count(res, err, "before the past"); err != nil {
		return err
	}
	// Of a collection that is gone, or that no longer keeps.
	res, err = s.db.ExecContext(ctx, `
		DELETE FROM drive_history WHERE NOT EXISTS (
			SELECT 1 FROM drive_collections c
			 WHERE c.id = drive_history.collection_id AND c.deleted_at IS NULL AND c.keep_seconds > 0)`)
	if err := count(res, err, "no longer kept"); err != nil {
		return err
	}
	if err := s.sweepHistoryCap(ctx, rep); err != nil {
		return err
	}
	// Asked-for times nobody has used for PinLife (they are not listed any
	// more; this only clears them away), and those of a collection that is
	// gone or no longer keeps.
	if _, err := s.db.ExecContext(ctx, s.rb(`DELETE FROM drive_pins WHERE asked_at <= ?`), fmtTime(now.Add(-PinLife))); err != nil {
		return fmt.Errorf("drive: sweep pins: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM drive_pins WHERE NOT EXISTS (
			SELECT 1 FROM drive_collections c
			 WHERE c.id = drive_pins.collection_id AND c.deleted_at IS NULL AND c.keep_seconds > 0)`); err != nil {
		return fmt.Errorf("drive: sweep pins: %w", err)
	}
	ahead := fmtTime(now.Add(time.Minute))
	if err := s.db.QueryRowContext(ctx, s.rb(`SELECT COUNT(*) FROM drive_collections WHERE deleted_at IS NULL AND updated_at > ?`), ahead).Scan(&rep.Ahead); err != nil {
		return fmt.Errorf("drive: sweep history: %w", err)
	}
	return nil
}

// sweepHistoryCap shortens the past of each collection whose held bytes are
// over Limits.MaxHistoryBytes. The bytes a past holds are those of its
// replaced and deleted states: an object lives from one put to the next
// put or delete of its file, so it is in exactly one of them (a moved
// state shares its object with a later state or with the live row). The
// newest states that fit are kept; the collection's past then begins at
// the end of the first state that did not, and everything that ended at or
// before then goes. Whole seconds go together, so a view never has holes:
// it is refused before the new beginning, and complete after it.
func (s *Store) sweepHistoryCap(ctx context.Context, rep *SweepReport) error {
	max := s.limits.MaxHistoryBytes
	if max <= 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, s.rb(`
		SELECT collection_id FROM drive_history
		 WHERE kind = 'file' AND cause IN ('replaced', 'deleted')
		 GROUP BY collection_id HAVING CAST(SUM(size) AS BIGINT) > ?`), max)
	if err != nil {
		return fmt.Errorf("drive: sweep history cap: %w", err)
	}
	var over []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("drive: sweep history cap: %w", err)
		}
		over = append(over, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("drive: sweep history cap: %w", err)
	}
	for _, id := range over {
		cut, err := s.historyCut(ctx, id, max)
		if err != nil {
			return err
		}
		if cut == "" {
			continue
		}
		tx, err := s.dialect.BeginWrite(ctx, s.db)
		if err != nil {
			return fmt.Errorf("drive: sweep history cap: begin: %w", err)
		}
		// The collection row first: it is the lock every writer takes. A
		// beginning already later than the cut (another node's sweep, a
		// restart) stays.
		if _, err := tx.ExecContext(ctx, s.rb(`
			UPDATE drive_collections SET kept_from = ? WHERE id = ? AND deleted_at IS NULL AND kept_from < ?`), cut, id, cut); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("drive: sweep history cap: %w", err)
		}
		res, err := tx.ExecContext(ctx, s.rb(`DELETE FROM drive_history WHERE collection_id = ? AND to_at <= ?`), id, cut)
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("drive: sweep history cap: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("drive: sweep history cap: commit: %w", err)
		}
		n, _ := res.RowsAffected()
		rep.History += n
		rep.HistoryCut++
	}
	return nil
}

// historyCut is the end time of the newest second of a collection's past
// that does not fit in max bytes, counting from now backwards; "" when it
// all fits.
func (s *Store) historyCut(ctx context.Context, collID string, max int64) (string, error) {
	rows, err := s.db.QueryContext(ctx, s.rb(`
		SELECT to_at, CAST(SUM(size) AS BIGINT) FROM drive_history
		 WHERE collection_id = ? AND kind = 'file' AND cause IN ('replaced', 'deleted')
		 GROUP BY to_at ORDER BY to_at DESC`), collID)
	if err != nil {
		return "", fmt.Errorf("drive: sweep history cap: %w", err)
	}
	defer rows.Close()
	var held int64
	for rows.Next() {
		var to string
		var size int64
		if err := rows.Scan(&to, &size); err != nil {
			return "", fmt.Errorf("drive: sweep history cap: %w", err)
		}
		held += size
		if held > max {
			return to, nil
		}
	}
	return "", rows.Err()
}
