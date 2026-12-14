package webdav

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-webdav"

	chdrive "github.com/loremlabs/thanks-computer/chassis/drive"
)

// THE DRIVE AS IT WAS (chassis/drive/history.go). A collection that keeps
// its past shows it at the top of its own tree:
//
//	/drive/.snapshot/                     the times someone asked to see
//	/drive/.snapshot/2026-12-13T0900Z/    the whole drive as it was then
//
// read-only, and put together when it is asked for: nothing was copied to
// make it. Getting a file back is reading it there and writing it into the
// drive. The folder is the head's own: no row is behind it, a stack's
// txco://drive/* ops never see it, and a real `.snapshot` a client made
// before is not shown while the collection keeps.
//
// A time is the state at the END of that second: to read a file from
// before a delete at 12:05:11, ask for 12:05:10 or earlier. Written in
// UTC, in any of timeLayouts; no colon is needed, so a name is one every
// client and filesystem can hold.
//
// HOW IT IS SERVED. A request for `.snapshot/<time>/…` is a request for the
// drive at that time and nothing else, so the principal is given the time
// (`at`) and its mount prefix grows by `/.snapshot/<time>`. Everything that
// reads the prefix (rel, href, hrefVia, leadInfo, the link entries) then
// builds the right address as it is, and a linked collection under a
// snapshot is followed as it is today, each read by its OWN past: one that
// does not reach back to the time shows nothing.
const snapshotDir = ".snapshot"

var (
	errSnapshotReadOnly = errors.New("webdav: this is the drive as it was, and cannot be changed; copy a file out of it into the drive")
	errSnapshotName     = errors.New("webdav: a snapshot is named by a UTC time, such as 2026-12-13T0900Z")
)

// timeLayouts are the ways a time is written, most exact first. A bare date
// is the start of that day.
var timeLayouts = []string{
	"2006-01-02T150405Z",
	"2006-01-02T15:04:05Z",
	"2006-01-02T1504Z",
	"2006-01-02T15:04Z",
	"2006-01-02",
}

// parseSnapshotTime reads a time name. Only these exact forms: a name that
// is nearly one is refused, not guessed at.
func parseSnapshotTime(name string) (time.Time, bool) {
	for _, l := range timeLayouts {
		if len(name) != len(l) {
			continue
		}
		if t, err := time.Parse(l, name); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// snapshotReq is what a request path says about `.snapshot`.
type snapshotReq struct {
	// under: the path is `.snapshot` or below it, in a collection that
	// keeps. Everything else about the request is ordinary when false.
	under bool
	// name is the time as the client wrote it ("" at `.snapshot` itself),
	// at the time it names, and ok whether it is one.
	name string
	at   time.Time
	ok   bool
	// exact: the path is `.snapshot/<name>` itself, with nothing below.
	exact bool
	// prefix is the mount prefix of the drive at that time.
	prefix string
}

// snapshotOf reads a request path (or a COPY/MOVE destination) against the
// principal's own collection. The NORMALIZED path decides, so a path
// written `/drive//.snapshot/…` is still under it; the prefix is only given
// for a path written plainly, which is what a view is served from.
func (c *Controller) snapshotOf(pr principal, urlPath string) snapshotReq {
	if pr.coll.Keep <= 0 {
		return snapshotReq{}
	}
	norm, err := chdrive.NormalizePath(c.rel(pr, urlPath))
	if err != nil || norm == "" {
		return snapshotReq{}
	}
	segs := strings.Split(norm, "/")
	if segs[0] != snapshotDir {
		return snapshotReq{}
	}
	sr := snapshotReq{under: true}
	if len(segs) == 1 {
		return sr
	}
	sr.name = segs[1]
	sr.exact = len(segs) == 2
	sr.at, sr.ok = parseSnapshotTime(sr.name)
	if want := pr.prefix + "/" + snapshotDir + "/" + sr.name; urlPath == want || strings.HasPrefix(urlPath, want+"/") {
		sr.prefix = want
	}
	return sr
}

// snapshotRoot reports whether a library name is `.snapshot` itself, in a
// request that is not already inside a snapshot.
func (f *fs) snapshotRoot(name string) bool {
	if !f.pr.at.IsZero() {
		return false
	}
	sr := f.c.snapshotOf(f.pr, name)
	return sr.under && sr.name == ""
}

// snapshotRootInfo is the `.snapshot` folder: no row is behind it.
func (c *Controller) snapshotRootInfo(pr principal) *webdav.FileInfo {
	return &webdav.FileInfo{Path: pr.prefix + "/" + snapshotDir + "/", IsDir: true, ModTime: pr.coll.UpdatedAt}
}

func errSnapshotWrite() error {
	return webdav.NewHTTPError(http.StatusForbidden, errSnapshotReadOnly)
}

// snapshotList is the listing of `.snapshot` itself: the folder, then the
// times someone asked to see, each by the name it was asked for.
func (f *fs) snapshotList(ctx context.Context) ([]webdav.FileInfo, error) {
	out := []webdav.FileInfo{*f.c.snapshotRootInfo(f.pr)}
	pins, err := f.c.store.Pins(ctx, f.pr.coll.ID)
	if err != nil {
		return nil, wrap(err)
	}
	for _, p := range pins {
		out = append(out, webdav.FileInfo{Path: f.pr.prefix + "/" + snapshotDir + "/" + p.Name + "/", IsDir: true, ModTime: p.At})
	}
	return out, nil
}

// servePin answers `MKCOL .snapshot/<time>`: the client asks to see the
// drive at that time. Nothing is made. The time is remembered and listed
// under `.snapshot/` for a while (chassis/drive/history.go), which is what
// lets a client that only opens what a folder lists get to it. A mount
// shows a refusal as an error of its own (an rclone mount: `mkdir:
// Input/output error`, measured 2026-12-14), so the sentence is for a
// client that shows a server's words.
func (c *Controller) servePin(w http.ResponseWriter, r *http.Request, pr principal, sr snapshotReq) {
	if !sr.ok {
		http.Error(w, errSnapshotName.Error(), http.StatusForbidden)
		return
	}
	err := c.store.Pin(r.Context(), pr.coll.ID, sr.name, sr.at)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, chdrive.ErrNoPast):
		msg := "this drive keeps nothing from that time"
		if h, ok := pr.coll.Horizon(c.store.Now()); ok {
			msg += ": the earliest it can show is " + h.UTC().Format("2006-01-02T150405Z") + ", and the latest is now"
		}
		http.Error(w, msg, http.StatusForbidden)
	default:
		serveStoreError(w, err)
	}
}

// touchPin renews an asked-for time that a request is reading, at most
// once a minute for each (a copy out of a snapshot is thousands of
// requests): best effort, and nothing when the time was never asked for.
func (c *Controller) touchPin(ctx context.Context, collID, name string) {
	key := collID + "/" + name
	now := c.now()
	if last, ok := c.pinTouched.Load(key); ok && now.Sub(last.(time.Time)) < time.Minute {
		return
	}
	c.pinTouched.Store(key, now)
	_ = c.store.TouchPin(ctx, collID, name)
}
