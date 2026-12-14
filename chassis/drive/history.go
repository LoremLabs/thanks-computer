package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"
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

// Horizon is the earliest time the collection can be read as of, and false
// when it keeps no past. It is the later of "Keep ago" and KeptFrom: the
// past begins when the collection was told to keep, and begins again
// whenever its record was broken (lockCollection) or cut short for space
// (the sweep).
func (c Collection) Horizon(now time.Time) (time.Time, bool) {
	if c.Keep <= 0 || c.KeptFrom.IsZero() {
		return time.Time{}, false
	}
	h := now.Add(-time.Duration(c.Keep) * time.Second).UTC().Truncate(time.Second)
	if c.KeptFrom.After(h) {
		h = c.KeptFrom
	}
	return h, true
}

// pastOf is the collection and the stamp for a read as of at: ErrNotFound
// when there is no such collection, ErrNoPast when it cannot show that
// time. Every as-of read checks this for ITSELF, per collection: a linked
// collection that does not reach back to a time must show nothing, and not
// the half of its tree that has not changed since.
func (s *Store) pastOf(ctx context.Context, collID string, at time.Time) (Collection, string, error) {
	c, ok, err := s.GetCollectionByID(ctx, collID)
	if err != nil {
		return Collection{}, "", err
	}
	if !ok {
		return Collection{}, "", ErrNotFound
	}
	at = at.UTC().Truncate(time.Second)
	now := s.now()
	h, keeps := c.Horizon(now)
	if !keeps || at.Before(h) || at.After(now) {
		return Collection{}, "", ErrNoPast
	}
	return c, fmtTime(at), nil
}

// asOfSQL selects, for one predicate on the path, the states that held at a
// time: the live rows whose present state had begun, and the ended states
// whose interval [from_at, to_at) holds it. Its arguments are the
// predicate's twice, each time followed by the stamp (twice for the
// history half).
func asOfSQL(pred string) string {
	return `
		SELECT resource_id, path, parent_path, kind, object_key, size, content_type, etag, updated_at, 1 AS live
		  FROM drive_resources
		 WHERE collection_id = ? AND ` + pred + ` AND deleted_at IS NULL AND updated_at <= ?
		UNION ALL
		SELECT resource_id, path, parent_path, kind, object_key, size, content_type, etag, from_at, 0 AS live
		  FROM drive_history
		 WHERE collection_id = ? AND ` + pred + ` AND from_at <= ? AND to_at > ?`
}

// statesAt runs asOfSQL and answers one state a path, by path. With stamps
// that never run backwards there IS only one; were two ever to show (a
// collection written before stamps were handed out under the lock), the one
// that began later is the one that held, and a live row wins a tie.
func (s *Store) statesAt(ctx context.Context, collID, stamp, pred string, arg any) ([]Resource, error) {
	rows, err := s.db.QueryContext(ctx, s.rb(asOfSQL(pred)), collID, arg, stamp, collID, arg, stamp, stamp)
	if err != nil {
		return nil, fmt.Errorf("drive: read as of: %w", err)
	}
	defer rows.Close()
	type state struct {
		r    Resource
		live bool
	}
	byPath := map[string]state{}
	for rows.Next() {
		var r Resource
		var key sql.NullString
		var began string
		var live int
		if err := rows.Scan(&r.ResourceID, &r.Path, &r.ParentPath, &r.Kind, &key, &r.Size, &r.ContentType, &r.ETag, &began, &live); err != nil {
			return nil, fmt.Errorf("drive: read as of: %w", err)
		}
		r.CollectionID = collID
		r.ObjectKey = key.String
		r.Depth = Depth(r.Path)
		r.UpdatedAt = parseTime(began)
		r.CreatedAt = r.UpdatedAt
		cur := state{r: r, live: live == 1}
		if old, dup := byPath[r.Path]; dup {
			if old.r.UpdatedAt.After(cur.r.UpdatedAt) || (old.r.UpdatedAt.Equal(cur.r.UpdatedAt) && old.live) {
				continue
			}
		}
		byPath[r.Path] = cur
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("drive: read as of: %w", err)
	}
	out := make([]Resource, 0, len(byPath))
	for _, st := range byPath {
		out = append(out, st.r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// StatAt is Stat as of a time: what was at p then. The root is the
// collection itself. ErrNoPast when the collection cannot show that time.
// A resource's UpdatedAt is when the state shown began.
func (s *Store) StatAt(ctx context.Context, collID, p string, at time.Time) (Resource, bool, error) {
	p, err := NormalizePath(p)
	if err != nil {
		return Resource{}, false, err
	}
	c, stamp, err := s.pastOf(ctx, collID, at)
	if err != nil {
		return Resource{}, false, err
	}
	if p == "" {
		return rootResource(c), true, nil
	}
	got, err := s.statesAt(ctx, collID, stamp, `path = ?`, p)
	if err != nil || len(got) == 0 {
		return Resource{}, false, err
	}
	return got[0], true, nil
}

// ListAt is the one-level listing of dir as of a time, by path: what a
// WebDAV PROPFIND of depth 1 shows. It does not say whether dir itself was
// there (StatAt does). ErrNoPast when the collection cannot show that time.
func (s *Store) ListAt(ctx context.Context, collID, dir string, at time.Time) ([]Resource, error) {
	dir, err := NormalizePath(dir)
	if err != nil {
		return nil, err
	}
	_, stamp, err := s.pastOf(ctx, collID, at)
	if err != nil {
		return nil, err
	}
	return s.statesAt(ctx, collID, stamp, `parent_path = ?`, dir)
}

// OpenAt opens the bytes of the file that was at p at a time. The object is
// asked for first: a state whose bytes are gone (they were reclaimed before
// the collection kept, or by a sweep of a chassis that does not know
// history) is ErrNotFound here, and not a body that stops half way.
func (s *Store) OpenAt(ctx context.Context, collID, p string, at time.Time) (io.ReadSeekCloser, Resource, error) {
	r, ok, err := s.StatAt(ctx, collID, p, at)
	if err != nil {
		return nil, Resource{}, err
	}
	if !ok {
		return nil, Resource{}, ErrNotFound
	}
	if r.Kind == KindDir {
		return nil, r, ErrIsDirectory
	}
	if _, err := s.objects.Stat(ctx, r.ObjectKey); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, Resource{}, ErrNotFound
		}
		return nil, Resource{}, fmt.Errorf("drive: open as of: %w", err)
	}
	return s.openResource(ctx, r)
}
