package irc

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// seqr delivers one log's entries in seq order, each once: a channel's,
// or a direct conversation's. Entries come from this node's own appends
// and from the relay, in any order. An early one waits for the gap before
// it to arrive, or to be read from the log (gapFill).
//
// The owner's lock (lk) guards it, and deliver is called with that lock
// held. deliver may stop the sequencer (the last member here removed), and
// then nothing more is delivered.
//
// gone, if set, is for a log that must never be recreated (a private
// room's, rooms.go): it is called, with the lock held, instead of following
// the log to a new generation, or when the log is found missing. It is
// expected to stop the sequencer.
type seqr struct {
	srv     *server
	lk      *sync.Mutex
	ref     notebook.Ref
	what    string // whose log, for the server's log: "a channel's"
	deliver func(e notebook.Entry)
	gone    func()

	// next is the seq to deliver next. It is 0 while nobody here is
	// listening: nothing to deliver to, and the head to start from is read
	// again by the next start. fillTo asks for a catch-up read up to that
	// seq, even with nothing pending.
	gen, retired int64
	next, fillTo int64
	pending      map[int64]notebook.Entry
	fill         *time.Timer
}

func newSeqr(srv *server, lk *sync.Mutex, ref notebook.Ref, what string, deliver func(notebook.Entry)) seqr {
	return seqr{srv: srv, lk: lk, ref: ref, what: what, deliver: deliver, pending: map[int64]notebook.Entry{}}
}

// startLocked reads the log's head, so that delivery starts after
// whatever the log holds now.
func (s *seqr) startLocked(ctx context.Context) error {
	head, ok, err := s.srv.logs.Stat(ctx, s.ref)
	if err != nil {
		return err
	}
	s.startAtLocked(head, ok)
	return nil
}

// startAtLocked starts delivery after head: the next seq, or 1 for a log
// that doesn't exist yet.
func (s *seqr) startAtLocked(head notebook.Head, ok bool) {
	s.gen, s.next = 0, 1
	if ok {
		s.gen, s.next = head.Generation, head.HighSeq+1
	}
}

// stopLocked forgets where delivery was: nobody here is listening.
func (s *seqr) stopLocked() {
	s.next, s.fillTo, s.pending = 0, 0, map[int64]notebook.Entry{}
	if s.fill != nil {
		s.fill.Stop()
		s.fill = nil
	}
}

// offer hands the sequencer an entry from the log: one this node just
// appended, or one relayed from another node.
func (s *seqr) offer(gen int64, e notebook.Entry) {
	s.lk.Lock()
	defer s.lk.Unlock()
	s.offerLocked(gen, e)
}

func (s *seqr) offerLocked(gen int64, e notebook.Entry) {
	if s.next == 0 || gen == s.retired {
		return
	}
	if gen != s.gen {
		if s.gone != nil {
			s.gone()
			return
		}
		s.newGenerationLocked(gen)
	}
	s.acceptLocked(e)
}

// newGenerationLocked follows the log to a new generation: it was
// recreated (only an operator can delete it), its seqs start again at 1,
// and the old generation's are stale.
func (s *seqr) newGenerationLocked(gen int64) {
	if s.gen != 0 {
		s.retired = s.gen
		s.pending = map[int64]notebook.Entry{}
	}
	s.gen, s.next, s.fillTo = gen, 1, 0
}

func (s *seqr) acceptLocked(e notebook.Entry) {
	switch {
	case e.Seq < s.next:
		return // delivered already
	case e.Seq > s.next:
		s.pending[e.Seq] = e
		s.armFillLocked()
		return
	}
	s.deliver(e)
	if s.next == 0 {
		return // stopped by what it delivered
	}
	s.next++
	s.flushLocked()
}

func (s *seqr) flushLocked() {
	for {
		p, ok := s.pending[s.next]
		if !ok {
			break
		}
		delete(s.pending, s.next)
		s.deliver(p)
		if s.next == 0 {
			return
		}
		s.next++
	}
	if len(s.pending) == 0 && s.fillTo < s.next && s.fill != nil {
		s.fill.Stop()
		s.fill = nil
	}
}

func (s *seqr) armFillLocked() {
	if s.fill == nil {
		s.fill = time.AfterFunc(s.srv.cfg.fillWait, s.gapFill)
	}
}

// advanceLocked reads the log up to upTo and delivers it, with the lock
// held: for a caller that needs delivery here to have reached a seq before
// it goes on (resume.go). A seq the log no longer has is skipped, as
// gapFill skips it. Delivery may have stopped by the time it returns.
func (s *seqr) advanceLocked(ctx context.Context, upTo int64) error {
	for s.next != 0 && s.next <= upTo {
		req := notebook.ReadReq{Ref: s.ref, UpTo: upTo, Limit: 500}
		if s.next > 1 {
			req.After = notebook.Cursor{Generation: s.gen, Seq: s.next - 1}
		}
		res, err := s.srv.logs.Read(ctx, req)
		if err != nil {
			return err
		}
		for _, e := range res.Entries {
			if e.Seq >= s.next && e.Seq <= upTo {
				s.next = e.Seq
				s.deliver(e)
				if s.next == 0 {
					return nil
				}
				s.next++
			}
		}
		if res.Next.IsZero() {
			if s.next <= upTo {
				s.next = upTo + 1
			}
			break
		}
	}
	if s.next != 0 {
		s.flushLocked()
	}
	return nil
}

// errTooFarBehind is a log with more to read again than a resumed
// connection is given (resume.go).
var errTooFarBehind = errors.New("irc: too much was said to read again")

// rereadLocked reads the log from the seq from up to what has been
// delivered here, with the lock held, and hands each entry to say: for
// one listener that is behind the others here (resume.go). It reads at
// most max entries.
func (s *seqr) rereadLocked(ctx context.Context, from int64, max int, say func(notebook.Entry)) error {
	to := s.next - 1
	if from < 1 {
		from = 1
	}
	if to-from+1 > int64(max) {
		return errTooFarBehind
	}
	for from <= to {
		req := notebook.ReadReq{Ref: s.ref, UpTo: to, Limit: 500}
		if from > 1 {
			req.After = notebook.Cursor{Generation: s.gen, Seq: from - 1}
		}
		res, err := s.srv.logs.Read(ctx, req)
		if err != nil {
			return err
		}
		for _, e := range res.Entries {
			if e.Seq >= from && e.Seq <= to {
				say(e)
				from = e.Seq + 1
			}
		}
		if res.Next.IsZero() {
			break
		}
	}
	return nil
}

// catchUp reads what the log has beyond what was delivered: after the
// relay may have lost frames, with nothing yet pending to show it.
func (s *seqr) catchUp(ctx context.Context) {
	s.lk.Lock()
	active := s.next != 0
	s.lk.Unlock()
	if !active {
		return
	}
	head, ok, err := s.srv.logs.Stat(ctx, s.ref)
	if err != nil || (!ok && s.gone == nil) {
		return
	}
	s.lk.Lock()
	defer s.lk.Unlock()
	if s.next == 0 {
		return
	}
	if s.gone != nil && (!ok || head.Generation != s.gen) {
		s.gone()
		return
	}
	if head.Generation == s.retired {
		return
	}
	if head.Generation != s.gen {
		s.newGenerationLocked(head.Generation)
	}
	if head.HighSeq >= s.next && head.HighSeq > s.fillTo {
		s.fillTo = head.HighSeq
		s.armFillLocked()
	}
}

// gapFill reads what the sequencer is still waiting for from the log, and
// skips past what the log no longer has (an expired entry).
func (s *seqr) gapFill() {
	s.lk.Lock()
	s.fill = nil
	if s.next == 0 {
		s.lk.Unlock()
		return
	}
	// The gap before the lowest entry held comes first; a catch-up target
	// beyond it is the next round's.
	from, gen := s.next, s.gen
	upTo := s.fillTo
	if len(s.pending) > 0 {
		lowest := int64(-1)
		for seq := range s.pending {
			if lowest < 0 || seq < lowest {
				lowest = seq
			}
		}
		upTo = lowest - 1
	}
	s.lk.Unlock()
	if upTo < from {
		return
	}

	// Exactly the gap: from up to the lowest entry held, or the head.
	req := notebook.ReadReq{Ref: s.ref, UpTo: upTo, Limit: 500}
	if from > 1 {
		req.After = notebook.Cursor{Generation: gen, Seq: from - 1}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	res, err := s.srv.logs.Read(ctx, req)
	cancel()

	s.lk.Lock()
	defer s.lk.Unlock()
	if s.next == 0 || s.gen != gen {
		return
	}
	if err != nil {
		var stale *notebook.StaleCursorError
		if s.gone != nil && errors.As(err, &stale) {
			s.gone() // the log was deleted and made again since
			return
		}
		s.srv.log.Warn("irc: reading "+s.what+" log to fill a gap", zap.String("err", err.Error()))
		s.armFillLocked()
		return
	}
	for _, e := range res.Entries {
		if e.Seq >= s.next && e.Seq <= upTo {
			s.next = e.Seq // a seq the log no longer has is skipped
			s.deliver(e)
			if s.next == 0 {
				return
			}
			s.next++
		}
	}
	if res.Next.IsZero() && s.next <= upTo {
		s.next = upTo + 1 // the whole gap was read: the rest is gone from the log
	}
	s.flushLocked()
	if len(s.pending) > 0 || s.fillTo >= s.next {
		s.armFillLocked()
	}
}
