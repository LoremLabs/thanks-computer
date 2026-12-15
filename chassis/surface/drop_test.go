package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// diskDrops is a DiskDrops in a directory of the test's, served as a web
// head would serve it.
func diskDrops(t *testing.T, now func() time.Time) (*DiskDrops, string) {
	t.Helper()
	dir := t.TempDir()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	d, err := NewDiskDrops(dir, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if now != nil {
		d.now = now
	}
	mux.Handle(DropPath, d)
	return d, dir
}

// handedDrops is a sealed share whose publisher has handed its keyboard to
// pat, on a hub with drops kept by d; and sam, another watcher.
func handedDrops(t *testing.T, lim Limits, d DropStore, now func() time.Time) (h *Hub, pub *Pub, pr *reader, pat, sam *Sub) {
	t.Helper()
	h = New(newMemStore(), "a", typing(lim), nil)
	if now != nil {
		h.now = now
	}
	t.Cleanup(h.Close)
	h.SetDrops(d)
	pub, pr = sealedShare(t, h)
	pat = keyed(t, h, pub, pr, "pat")
	sam = keyed(t, h, pub, pr, "sam")
	say(t, pub, "open", `{"type":"open","to":"`+pat.id+`"}`)
	return h, pub, pr, pat, sam
}

// slot asks for a place for size bytes for the watcher to, and returns the
// answer.
func slot(t *testing.T, pub *Pub, pr *reader, to string, size int64, ref string) dropAnswer {
	t.Helper()
	say(t, pub, "slot", `{"type":"slot","to":"`+to+`","size":`+jsonInt(size)+`,"ref":"`+ref+`"}`)
	var a dropAnswer
	pr.until(t, "the answer to "+ref, func(f frame) bool {
		a = dropAnswer{}
		return f.text && json.Unmarshal(f.data, &a) == nil && a.Type == "slot" && a.Ref == ref
	})
	return a
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func do(t *testing.T, method, url string, body []byte, length int64) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if length >= 0 {
		req.ContentLength = length
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

// files is how many drops are in dir.
func files(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// eventually waits for ok, a while.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never %s", what)
}

// TestDrop: the publisher is told it may ask for drops, and how large. It
// asks for a place for the watcher it handed its keyboard to, is given
// one, and the bytes put there are fetched back, and gone once it says it
// is done with them.
func TestDrop(t *testing.T) {
	d, dir := diskDrops(t, nil)
	_, pub, pr, pat, _ := handedDrops(t, Limits{}, d, nil)

	a := slot(t, pub, pr, pat.id, 11, "r1")
	if a.Error != "" || a.ID == "" || a.Put == "" || a.Get == "" || a.Put == a.Get || a.For != 600 {
		t.Fatalf("answered %+v", a)
	}
	if code, _ := do(t, "GET", a.Get, nil, -1); code != http.StatusNotFound {
		t.Fatalf("a GET before the PUT: %d", code)
	}
	if code, _ := do(t, "GET", a.Put, nil, -1); code != http.StatusForbidden {
		t.Fatalf("a GET with the PUT's URL: %d", code)
	}
	if code, _ := do(t, "PUT", a.Get, []byte("hello world"), -1); code != http.StatusForbidden {
		t.Fatalf("a PUT with the GET's URL: %d", code)
	}
	if code, _ := do(t, "PUT", a.Put, []byte("hello world!"), -1); code != http.StatusBadRequest {
		t.Fatalf("a PUT of another size: %d", code)
	}
	if code, _ := do(t, "PUT", a.Put, []byte("hello world"), -1); code != http.StatusOK {
		t.Fatalf("the PUT: %d", code)
	}
	if code, b := do(t, "GET", a.Get, nil, -1); code != http.StatusOK || string(b) != "hello world" {
		t.Fatalf("the GET: %d %q", code, b)
	}
	if n := files(t, dir); n != 1 {
		t.Fatalf("%d files, want 1", n)
	}

	say(t, pub, "dropped", `{"type":"dropped","id":"`+a.ID+`"}`)
	eventually(t, "deleted", func() bool { return files(t, dir) == 0 })
	if code, _ := do(t, "GET", a.Get, nil, -1); code != http.StatusForbidden {
		t.Fatalf("a GET once dropped: %d", code)
	}
	if code, _ := do(t, "PUT", a.Put, []byte("hello world"), -1); code != http.StatusForbidden {
		t.Fatalf("a PUT once dropped: %d", code)
	}
	// Said twice, or of a drop there never was: nothing to do.
	say(t, pub, "dropped", `{"type":"dropped","id":"`+a.ID+`"}`)
}

// TestDropRefused: a place is only for the watcher the publisher has
// handed its keyboard to, of a size it may have, while the share and the
// account have drops left.
func TestDropRefused(t *testing.T) {
	d, _ := diskDrops(t, nil)
	_, pub, pr, pat, sam := handedDrops(t, Limits{DropMax: 100, DropsOpen: 2, DropsDay: 3, DropDayBytes: 250}, d, nil)

	if a := slot(t, pub, pr, sam.id, 10, "sam"); a.Error != DropNotTyping || a.Put != "" {
		t.Fatalf("for sam: %+v", a)
	}
	if a := slot(t, pub, pr, pat.id, 101, "big"); a.Error != DropTooLarge {
		t.Fatalf("too large: %+v", a)
	}
	one := slot(t, pub, pr, pat.id, 100, "one")
	two := slot(t, pub, pr, pat.id, 100, "two")
	if one.Error != "" || two.Error != "" {
		t.Fatalf("%+v %+v", one, two)
	}
	if a := slot(t, pub, pr, pat.id, 10, "three"); a.Error != DropTooMany {
		t.Fatalf("a third open: %+v", a)
	}
	say(t, pub, "dropped", `{"type":"dropped","id":"`+one.ID+`"}`)
	if a := slot(t, pub, pr, pat.id, 100, "bytes"); a.Error != DropAllowance {
		t.Fatalf("over the day's bytes: %+v", a)
	}
	say(t, pub, "dropped", `{"type":"dropped","id":"`+two.ID+`"}`)
	if a := slot(t, pub, pr, pat.id, 10, "four"); a.Error != "" {
		t.Fatalf("a fourth: %+v", a)
	}
	// Refused, it wasn't counted: this is the fourth counted.
	if a := slot(t, pub, pr, pat.id, 10, "five"); a.Error != DropAllowance {
		t.Fatalf("a fourth in a day: %+v", a)
	}

	// Nobody handed the keyboard: none for anybody.
	say(t, pub, "open", `{"type":"open"}`)
	if a := slot(t, pub, pr, pat.id, 10, "closed"); a.Error != DropOff {
		t.Fatalf("with nobody typing: %+v", a)
	}

	for _, bad := range []string{`{}`, `{"to":"x","size":0,"ref":"r"}`, `{"to":"x","size":1}`, `{"to":"x","size":1,"ref":"` + strings.Repeat("r", 65) + `"}`} {
		if err := pub.Control(context.Background(), "slot", []byte(bad)); err == nil {
			t.Errorf("slot %s: no error", bad)
		}
	}
	if err := pub.Control(context.Background(), "dropped", []byte(`{}`)); err == nil {
		t.Error("dropped with no id: no error")
	}
}

// TestDropsOff: without a store, or without typing, the messages are
// unknown and the publisher isn't told it may drop.
func TestDropsOff(t *testing.T) {
	d, _ := diskDrops(t, nil)
	for _, c := range []struct {
		name  string
		input bool
		store DropStore
	}{{"no store", true, nil}, {"no typing", false, d}} {
		lim := Limits{}
		if c.input {
			lim = typing(lim)
		}
		h := newHub(t, newMemStore(), "a", lim)
		h.SetDrops(c.store)
		pub, pr := sealedShare(t, h)
		pr.until(t, "the watchers, sealed", func(f frame) bool {
			var tw struct {
				Type  string `json:"type"`
				Rate  int    `json:"rate"`
				Drops int64  `json:"drops"`
			}
			if !f.text || json.Unmarshal(f.data, &tw) != nil || tw.Type != "watchers" || tw.Rate == 0 {
				return false
			}
			if tw.Drops != 0 {
				t.Errorf("%s: told drops %d", c.name, tw.Drops)
			}
			return true
		})
		if err := pub.Control(context.Background(), "slot", []byte(`{"to":"x","size":1,"ref":"r"}`)); err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Errorf("%s: slot: %v", c.name, err)
		}
	}

	// On: told, and how large.
	h := newHub(t, newMemStore(), "a", typing(Limits{DropMax: 1234}))
	h.SetDrops(d)
	_, pr := sealedShare(t, h)
	pr.until(t, "the watchers, with drops", func(f frame) bool {
		var tw struct {
			Drops int64 `json:"drops"`
		}
		return f.text && json.Unmarshal(f.data, &tw) == nil && tw.Drops == 1234
	})
}

// countingDrops is a DropStore that counts what it deletes.
type countingDrops struct {
	DropStore
	deleted atomic.Int32
}

func (c *countingDrops) Delete(ctx context.Context, key string) error {
	c.deleted.Add(1)
	return c.DropStore.Delete(ctx, key)
}

// TestDropsGone: a drop not said to be done is deleted once its URLs have
// run out, and when the share ends.
func TestDropsGone(t *testing.T) {
	d, dir := diskDrops(t, nil)
	c := &countingDrops{DropStore: d}
	var mins atomic.Int64
	start := time.Now()
	_, pub, pr, pat, _ := handedDrops(t, Limits{}, c, func() time.Time { return start.Add(time.Duration(mins.Load()) * time.Minute) })

	old := slot(t, pub, pr, pat.id, 3, "old")
	mins.Store(5)
	young := slot(t, pub, pr, pat.id, 3, "young")
	for _, a := range []dropAnswer{old, young} {
		if code, _ := do(t, "PUT", a.Put, []byte("abc"), -1); code != http.StatusOK {
			t.Fatalf("PUT: %d", code)
		}
	}
	mins.Store(10)
	pub.s.expireDrops()
	eventually(t, "the old one deleted", func() bool { return c.deleted.Load() == 1 })
	if files(t, dir) != 1 {
		t.Fatalf("%d files, want the young one's", files(t, dir))
	}

	pub.Close()
	eventually(t, "the young one deleted", func() bool { return c.deleted.Load() == 2 && files(t, dir) == 0 })
}

// TestDiskDrops: the store on its own: a PUT needs its length, a place
// whose time has run out takes and serves nothing, and a restart deletes
// what was kept.
func TestDiskDrops(t *testing.T) {
	var at atomic.Int64
	start := time.Now()
	d, dir := diskDrops(t, func() time.Time { return start.Add(time.Duration(at.Load()) * time.Second) })
	ctx := context.Background()

	put, get, err := d.Slot(ctx, "s/1", 4, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(put, "http://") || !strings.Contains(put, DropPath) {
		t.Fatalf("put %q", put)
	}
	// Chunked, with no length given: refused.
	req, _ := http.NewRequest("PUT", put, io.MultiReader(strings.NewReader("da"), strings.NewReader("ta")))
	req.ContentLength = -1
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusLengthRequired {
		t.Fatalf("a PUT with no length: %v %v", res, err)
	}
	if code, _ := do(t, "POST", put, []byte("data"), -1); code != http.StatusMethodNotAllowed {
		t.Fatalf("a POST: %d", code)
	}
	if code, _ := do(t, "PUT", put, []byte("data"), -1); code != http.StatusOK {
		t.Fatalf("the PUT: %d", code)
	}
	if code, _ := do(t, "GET", strings.TrimSuffix(get, "0")+"1", nil, -1); code != http.StatusForbidden {
		t.Fatalf("another token: %d", code)
	}
	at.Store(60)
	if code, _ := do(t, "GET", get, nil, -1); code != http.StatusForbidden {
		t.Fatalf("a GET once its time has run out: %d", code)
	}
	if code, _ := do(t, "PUT", put, []byte("data"), -1); code != http.StatusForbidden {
		t.Fatalf("a PUT once its time has run out: %d", code)
	}
	// The next place made deletes those whose time ran out.
	if _, _, err := d.Slot(ctx, "s/2", 4, time.Minute); err != nil {
		t.Fatal(err)
	}
	if n := files(t, dir); n != 0 {
		t.Fatalf("%d files, want none", n)
	}

	// A new store in the same directory deletes what an old one left.
	if err := os.WriteFile(dir+"/drop-left", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDiskDrops(dir, "http://x", nil); err != nil {
		t.Fatal(err)
	}
	if n := files(t, dir); n != 0 {
		t.Fatalf("%d files left, want none", n)
	}
}
