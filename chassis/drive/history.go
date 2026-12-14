package drive

import (
	"context"
	"fmt"
	"strconv"
)

// A collection that KEEPS (Collection.Keep > 0) can be read as it was at a
// time: the WebDAV head shows it under `.snapshot/<time>/`. Nothing is
// copied on a timer. The store records a state when a change ENDS it, and
// a view at T is put together when it is asked for: the live rows whose
// present state began at or before T, and the ended states whose interval
// holds T.
//
// What is recorded: one row of drive_history per ended state of a path,
// written by the change that ends it, in the same transaction and with the
// same WHERE as the statement that ends it, so that what is recorded is
// exactly what is changed:
//
//	replaced  a put over a file: the old bytes are still the row's object
//	deleted   a delete, or what a move or a copy overwrote
//	moved     the path a file or a folder left (its bytes are still live)
//
// A live row's present state began at its updated_at: every statement that
// changes a live row sets it. The interval of an ended state is
// [from_at, to_at), in the collection's own stamps, which never run
// backwards (collState.Stamp). A state that began and ended in one second
// is not recorded: no time falls inside it, and its row would only hold
// its bytes.
//
// Every writer records, a stack's ops and a WebDAV client alike: a view of
// the past is only right if every change is in it.

// The causes a state ended for.
const (
	causeReplaced = "replaced"
	causeDeleted  = "deleted"
	causeMoved    = "moved"
)

// histSuffix is what a history row's id adds to the resource's: the sync
// token of the change that ended the state. A resource ends at most one
// state per change, and a change has one token.
func histSuffix(token int64) string { return "@" + strconv.FormatInt(token, 10) }

// recordEnded copies the live rows matching where into drive_history as
// states ending now, for cause. where and args are those of the statement
// that is about to end them; it must select live rows of one collection.
// The casts are for Postgres, which will not guess a parameter's type in a
// SELECT list.
func (s *Store) recordEnded(ctx context.Context, tx txq, token int64, now, cause, where string, args ...any) error {
	q := `
		INSERT INTO drive_history (hist_id, collection_id, path, parent_path, kind, object_key, size, content_type, etag, resource_id, from_at, to_at, cause)
		SELECT resource_id || CAST(? AS TEXT), collection_id, path, parent_path, kind, object_key, size, content_type, etag, resource_id,
		       updated_at, CAST(? AS TEXT), CAST(? AS TEXT)
		  FROM drive_resources
		 WHERE ` + where + ` AND updated_at < CAST(? AS TEXT)`
	all := append([]any{histSuffix(token), now, cause}, args...)
	all = append(all, now)
	if _, err := tx.ExecContext(ctx, s.rb(q), all...); err != nil {
		return fmt.Errorf("drive: record history: %w", err)
	}
	return nil
}
