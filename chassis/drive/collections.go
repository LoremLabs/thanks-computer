package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/hxid"
)

var collectionNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]{0,127}$`)

// ValidCollectionName reports whether name is a collection name: a URL
// segment of up to 128 chars (ops use short lowercase names; a pony's
// collection is its slug).
func ValidCollectionName(name string) bool {
	return collectionNameRE.MatchString(name) && name != "." && name != ".."
}

// Collection is a live drive_collections row.
type Collection struct {
	ID            string
	Tenant        string
	Name          string
	SyncToken     int64
	BytesUsed     int64
	ResourceCount int64
	// Policy is what a WebDAV CLIENT may do, by subtree (policy.go). The
	// stack's own txco://drive/* ops are never subject to it.
	Policy Policy
	// Links are other collections shown inside this one, each at a folder
	// path (links.go). The WebDAV head follows them; the ops never do.
	Links Links
	// Keep is how long, in seconds, the collection keeps what it was
	// (history.go); 0 is not at all, which is every collection's default.
	Keep int64
	// KeptFrom is when its past begins: when it was told to keep, or later
	// if the record was broken or cut short since. Zero while Keep is 0.
	KeptFrom time.Time
	// HistToken is the sync token of the last change made by a writer that
	// records history. Every such writer leaves it equal to SyncToken, so
	// a difference means a writer that does not record changed the drive.
	HistToken int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

const collectionCols = `id, tenant, name, sync_token, bytes_used, resource_count, created_at, updated_at, policy, links, keep_seconds, kept_from, hist_token`

func scanCollection(r rowScanner) (Collection, error) {
	var c Collection
	var created, updated string
	var policy, links, keptFrom sql.NullString
	if err := r.Scan(&c.ID, &c.Tenant, &c.Name, &c.SyncToken, &c.BytesUsed, &c.ResourceCount, &created, &updated, &policy, &links, &c.Keep, &keptFrom, &c.HistToken); err != nil {
		return Collection{}, err
	}
	c.CreatedAt = parseTime(created)
	c.UpdatedAt = parseTime(updated)
	if keptFrom.String != "" {
		c.KeptFrom = parseTime(keptFrom.String)
	}
	// A stored policy that no longer parses is dropped rather than fatal:
	// the head then allows, which is every collection's default. Validate()
	// at the write door is what keeps a bad policy from landing.
	c.Policy, _ = ParsePolicy(policy.String)
	// The same for links: one that no longer parses shows nothing linked.
	c.Links, _ = ParseLinks(links.String)
	return c, nil
}

// SetCollectionPolicy replaces a collection's client policy; an empty
// policy clears it (every verb allowed again).
func (s *Store) SetCollectionPolicy(ctx context.Context, tenant, name string, p Policy) (Collection, error) {
	if err := p.Validate(); err != nil {
		return Collection{}, err
	}
	res, err := s.db.ExecContext(ctx, s.rb(`
		UPDATE drive_collections SET policy = ?, updated_at = `+laterOf+`
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`),
		append([]any{p.String()}, laterArgs(fmtTime(s.now()), tenant, strings.TrimSpace(name))...)...)
	if err != nil {
		return Collection{}, fmt.Errorf("drive: set collection policy: %w", err)
	}
	if n, aerr := res.RowsAffected(); aerr == nil && n == 0 {
		return Collection{}, ErrNotFound
	}
	c, found, err := s.GetCollection(ctx, tenant, name)
	if err != nil {
		return Collection{}, err
	}
	if !found {
		return Collection{}, ErrNotFound
	}
	return c, nil
}

// SetCollectionLinks replaces a collection's links (links.go); empty links
// clear them.
func (s *Store) SetCollectionLinks(ctx context.Context, tenant, name string, l Links) (Collection, error) {
	if err := l.Validate(); err != nil {
		return Collection{}, err
	}
	res, err := s.db.ExecContext(ctx, s.rb(`
		UPDATE drive_collections SET links = ?, updated_at = `+laterOf+`
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`),
		append([]any{l.String()}, laterArgs(fmtTime(s.now()), tenant, strings.TrimSpace(name))...)...)
	if err != nil {
		return Collection{}, fmt.Errorf("drive: set collection links: %w", err)
	}
	if n, aerr := res.RowsAffected(); aerr == nil && n == 0 {
		return Collection{}, ErrNotFound
	}
	c, found, err := s.GetCollection(ctx, tenant, name)
	if err != nil {
		return Collection{}, err
	}
	if !found {
		return Collection{}, ErrNotFound
	}
	return c, nil
}

// EnsureCollection returns the tenant's live collection of that name,
// creating it when absent. A soft-deleted collection of the same name is
// NOT resurrected — its resources are tombstoned under the old id and a new
// collection starts empty. created reports a fresh row.
func (s *Store) EnsureCollection(ctx context.Context, tenant, name string) (Collection, bool, error) {
	name = strings.TrimSpace(name)
	if tenant == "" {
		return Collection{}, false, errors.New("drive: empty tenant")
	}
	if !ValidCollectionName(name) {
		return Collection{}, false, fmt.Errorf("drive: collection name %q must be a URL segment ([A-Za-z0-9._~-], up to 128 chars)", name)
	}
	// Two attempts: a concurrent creator can win the INSERT between our
	// SELECT and ours (there is no row to lock yet); on Postgres the failed
	// statement aborts the transaction, so the recovery is a fresh one that
	// finds theirs.
	for attempt := 0; ; attempt++ {
		c, created, err := s.ensureCollectionOnce(ctx, tenant, name)
		if err != nil && attempt == 0 && s.dialect.IsUniqueViolationGeneric(err) {
			continue
		}
		if err != nil {
			return Collection{}, false, err
		}
		return c, created, nil
	}
}

func (s *Store) ensureCollectionOnce(ctx context.Context, tenant, name string) (Collection, bool, error) {
	now := fmtTime(s.now())
	tx, err := s.dialect.BeginWrite(ctx, s.db)
	if err != nil {
		return Collection{}, false, fmt.Errorf("drive: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	c, err := scanCollection(tx.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`+lock(s)), tenant, name))
	created := false
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id := "dc_" + hxid.NewTimeSort().String()
		if _, err := tx.ExecContext(ctx, s.rb(`
			INSERT INTO drive_collections (`+collectionCols+`, deleted_at)
			VALUES (?, ?, ?, 0, 0, 0, ?, ?, '', '', 0, '', 0, NULL)`),
			id, tenant, name, now, now); err != nil {
			if s.dialect.IsUniqueViolationGeneric(err) {
				return Collection{}, false, err // caller retries
			}
			return Collection{}, false, fmt.Errorf("drive: insert collection: %w", err)
		}
		created = true
		c, err = scanCollection(tx.QueryRowContext(ctx, s.rb(`SELECT `+collectionCols+` FROM drive_collections WHERE id = ?`), id))
		if err != nil {
			return Collection{}, false, fmt.Errorf("drive: reread collection: %w", err)
		}
	case err != nil:
		return Collection{}, false, fmt.Errorf("drive: lookup collection: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Collection{}, false, fmt.Errorf("drive: commit: %w", err)
	}
	return c, created, nil
}

// GetCollection returns the tenant's live collection of that name.
func (s *Store) GetCollection(ctx context.Context, tenant, name string) (Collection, bool, error) {
	c, err := scanCollection(s.db.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`), tenant, strings.TrimSpace(name)))
	if errors.Is(err, sql.ErrNoRows) {
		return Collection{}, false, nil
	}
	if err != nil {
		return Collection{}, false, fmt.Errorf("drive: get collection: %w", err)
	}
	return c, true, nil
}

// GetCollectionByID returns a live collection by id.
func (s *Store) GetCollectionByID(ctx context.Context, id string) (Collection, bool, error) {
	return s.getCollectionByIDQ(ctx, s.db, id, false)
}

func (s *Store) getCollectionByIDQ(ctx context.Context, q txq, id string, forUpdate bool) (Collection, bool, error) {
	sfx := ""
	if forUpdate {
		sfx = lock(s)
	}
	c, err := scanCollection(q.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections WHERE id = ? AND deleted_at IS NULL`+sfx), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Collection{}, false, nil
	}
	if err != nil {
		return Collection{}, false, fmt.Errorf("drive: get collection: %w", err)
	}
	return c, true, nil
}

// ListCollections returns the tenant's live collections by name.
func (s *Store) ListCollections(ctx context.Context, tenant string) ([]Collection, error) {
	rows, err := s.db.QueryContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections
		 WHERE tenant = ? AND deleted_at IS NULL ORDER BY name`), tenant)
	if err != nil {
		return nil, fmt.Errorf("drive: list collections: %w", err)
	}
	defer rows.Close()
	var out []Collection
	for rows.Next() {
		c, err := scanCollection(rows)
		if err != nil {
			return nil, fmt.Errorf("drive: scan collection: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetCollectionKeep sets how long, in seconds, a collection keeps what it
// was (history.go); 0 turns that off. It is brought down to
// Limits.MaxHistorySeconds, so a stack asks and the operator bounds; the
// collection it returns says what was set. A stack calls this on every
// ensure, so the same value again changes nothing, and the collection's
// past does not begin again.
//
//   - from 0: its past begins now, and every change so far is accounted for
//     (hist_token).
//   - raised: its past does not reach further back than it did. The states
//     that ended more than the OLD keep ago may already be swept, so the
//     past begins no earlier than that; the longer window fills as time
//     passes.
//   - lowered: nothing to do here. The horizon is counted from now.
//   - to 0: its history goes, and its bytes at the next sweep.
func (s *Store) SetCollectionKeep(ctx context.Context, tenant, name string, seconds int64) (Collection, error) {
	if seconds < 0 {
		return Collection{}, ErrBadKeep
	}
	if max := s.limits.MaxHistorySeconds; seconds > max {
		seconds = max
	}
	tx, err := s.dialect.BeginWrite(ctx, s.db)
	if err != nil {
		return Collection{}, fmt.Errorf("drive: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	c, err := scanCollection(tx.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`+lock(s)), tenant, strings.TrimSpace(name)))
	if errors.Is(err, sql.ErrNoRows) {
		return Collection{}, ErrNotFound
	}
	if err != nil {
		return Collection{}, fmt.Errorf("drive: lock collection: %w", err)
	}
	if seconds == c.Keep {
		return c, nil
	}
	// The collection's own stamp, as a change takes it: its past must not
	// begin before a change that is already stamped.
	now := s.stampFor(c.UpdatedAt)
	switch {
	case seconds == 0:
		if _, err := tx.ExecContext(ctx, s.rb(`UPDATE drive_collections SET keep_seconds = 0, kept_from = '' WHERE id = ?`), c.ID); err != nil {
			return Collection{}, fmt.Errorf("drive: set collection keep: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.rb(`DELETE FROM drive_history WHERE collection_id = ?`), c.ID); err != nil {
			return Collection{}, fmt.Errorf("drive: clear collection history: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.rb(`DELETE FROM drive_pins WHERE collection_id = ?`), c.ID); err != nil {
			return Collection{}, fmt.Errorf("drive: clear collection pins: %w", err)
		}
	case c.Keep == 0:
		if _, err := tx.ExecContext(ctx, s.rb(`
			UPDATE drive_collections SET keep_seconds = ?, kept_from = ?, hist_token = sync_token WHERE id = ?`), seconds, now, c.ID); err != nil {
			return Collection{}, fmt.Errorf("drive: set collection keep: %w", err)
		}
	default:
		from := fmtTime(c.KeptFrom)
		if seconds > c.Keep {
			if reach := fmtTime(parseTime(now).Add(-time.Duration(c.Keep) * time.Second)); reach > from {
				from = reach
			}
		}
		if _, err := tx.ExecContext(ctx, s.rb(`UPDATE drive_collections SET keep_seconds = ?, kept_from = ? WHERE id = ?`), seconds, from, c.ID); err != nil {
			return Collection{}, fmt.Errorf("drive: set collection keep: %w", err)
		}
	}
	got, err := scanCollection(tx.QueryRowContext(ctx, s.rb(`SELECT `+collectionCols+` FROM drive_collections WHERE id = ?`), c.ID))
	if err != nil {
		return Collection{}, fmt.Errorf("drive: reread collection: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Collection{}, fmt.Errorf("drive: commit: %w", err)
	}
	return got, nil
}

// DeleteCollection soft-deletes the tenant's collection of that name and
// tombstones its live resources. Refuses (ErrNotEmpty) when the collection
// holds live resources unless force. Returns false (no error) when there is
// no such live collection. No mutation events are emitted: the collection
// itself is the subscription a consumer keys on.
func (s *Store) DeleteCollection(ctx context.Context, tenant, name string, force bool) (bool, error) {
	tx, err := s.dialect.BeginWrite(ctx, s.db)
	if err != nil {
		return false, fmt.Errorf("drive: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	c, err := scanCollection(tx.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections
		 WHERE tenant = ? AND name = ? AND deleted_at IS NULL`+lock(s)), tenant, strings.TrimSpace(name)))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("drive: lock collection: %w", err)
	}
	if c.ResourceCount > 0 && !force {
		return false, ErrNotEmpty
	}
	now := s.stampFor(c.UpdatedAt)
	token := c.SyncToken + 1
	if _, err := tx.ExecContext(ctx, s.rb(`
		UPDATE drive_resources SET deleted_at = ?, modseq = ?, updated_at = ?
		 WHERE collection_id = ? AND deleted_at IS NULL`), now, token, now, c.ID); err != nil {
		return false, fmt.Errorf("drive: tombstone resources: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rb(`
		UPDATE drive_collections SET deleted_at = ?, sync_token = ?, bytes_used = 0, resource_count = 0, updated_at = ?
		 WHERE id = ?`), now, token, now, c.ID); err != nil {
		return false, fmt.Errorf("drive: delete collection: %w", err)
	}
	// Its past goes with it: nothing can be read as of a time in a
	// collection that is gone, and the rows would hold their bytes.
	if _, err := tx.ExecContext(ctx, s.rb(`DELETE FROM drive_history WHERE collection_id = ?`), c.ID); err != nil {
		return false, fmt.Errorf("drive: delete collection history: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rb(`DELETE FROM drive_pins WHERE collection_id = ?`), c.ID); err != nil {
		return false, fmt.Errorf("drive: delete collection pins: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("drive: commit: %w", err)
	}
	return true, nil
}

// collState is what lockCollection reads: the counters every mutation
// checks and advances, and the stamp the mutation writes.
type collState struct {
	Collection
	// Stamp is the time of this change, as it is stored: the clock, or the
	// collection's own last stamp when that is later. Read under the lock,
	// so a collection's stamps never run backwards, whatever order two
	// nodes' clocks or two requests' arrivals would have given them. A
	// view of the drive as it was at a time (history.go) rests on that.
	Stamp string
	// restart is set at the lock when the collection keeps its past and a
	// writer that does not record has changed it since the last one that
	// does: the past begins again at this change (advance writes it).
	restart bool
}

// records reports whether this change must leave the states it ends in
// drive_history.
func (c collState) records() bool { return c.Keep > 0 }

// stampFor is the stamp of a change to a collection last changed at last.
func (s *Store) stampFor(last time.Time) string {
	t := s.now()
	if last.After(t) {
		t = last
	}
	return fmtTime(t)
}

// laterOf sets a time column to the given time unless the column is
// already later: a write that is not a change of the collection's files
// (its policy, its links) must not pull the collection's stamp back.
// Stored times are fixed-width UTC text, so they compare as text.
const laterOf = `CASE WHEN updated_at > ? THEN updated_at ELSE ? END`

func laterArgs(now string, rest ...any) []any {
	return append([]any{now, now}, rest...)
}

// lockCollection reads (and on Postgres row-locks) the live collection's
// counters inside a write tx.
func (s *Store) lockCollection(ctx context.Context, tx txq, id string) (collState, error) {
	c, err := scanCollection(tx.QueryRowContext(ctx, s.rb(`
		SELECT `+collectionCols+` FROM drive_collections WHERE id = ? AND deleted_at IS NULL`+lock(s)), id))
	if errors.Is(err, sql.ErrNoRows) {
		return collState{}, ErrNotFound
	}
	if err != nil {
		return collState{}, fmt.Errorf("drive: lock collection: %w", err)
	}
	st := collState{Collection: c, Stamp: s.stampFor(c.UpdatedAt)}
	// A view of the past is only right if every change since KeptFrom is
	// recorded. A writer that records leaves hist_token equal to the sync
	// token; a chassis from before history (one node of a rolling deploy)
	// moves the sync token alone. Its changes are in no record, so the
	// past this collection can show begins again here: a time before this
	// is refused, where it would otherwise show a drive that never was.
	if st.records() && c.HistToken != c.SyncToken {
		st.restart = true
		st.KeptFrom = parseTime(st.Stamp)
	}
	return st, nil
}

// advance writes the collection's new sync_token and counters, and
// hist_token beside it: this writer records history (lockCollection).
func (s *Store) advance(ctx context.Context, tx txq, c collState, now string) error {
	if _, err := tx.ExecContext(ctx, s.rb(`
		UPDATE drive_collections SET sync_token = ?, hist_token = ?, bytes_used = ?, resource_count = ?, updated_at = ?
		 WHERE id = ?`), c.SyncToken, c.SyncToken, c.BytesUsed, c.ResourceCount, now, c.ID); err != nil {
		return fmt.Errorf("drive: advance sync token: %w", err)
	}
	if c.restart {
		if _, err := tx.ExecContext(ctx, s.rb(`UPDATE drive_collections SET kept_from = ? WHERE id = ?`), now, c.ID); err != nil {
			return fmt.Errorf("drive: restart history: %w", err)
		}
	}
	return nil
}
