package edgeproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// Holder is the edge's side of custody (custody.go): it keeps one client's
// connection, carries its bytes to a chassis node in frames, and when the
// node releases the connection, takes it to another. It is here, beside
// the chassis's side, so the two are tested against each other; an edge
// builds its handler around it.
//
// The zero value needs only Dial.
type Holder struct {
	// Dial opens a connection to a node and writes the PROXY header on
	// it, with CustodyTLV(state): nil for a client's first connection,
	// then whatever the last node released. Which node is Dial's choice.
	Dial func(ctx context.Context, state []byte) (net.Conn, error)

	// Wait is how long a released connection is kept while no node takes
	// it. The client hears nothing meanwhile, and its own keepalive goes
	// unanswered, so this stays well under a client's timeout. 0: 15s.
	Wait time.Duration
	// Retry is the pause between nodes tried. 0: 250ms.
	Retry time.Duration
	// Moved, if set, is called each time a node takes a released
	// connection: how long the client was without one.
	Moved func(parked time.Duration)
}

// The ways a held connection ends. Anything else is an error from the
// client's connection or a node's.
var (
	// ErrNoNode: a node released the connection and no other took it in
	// time.
	ErrNoNode = errors.New("edgeproxy: no node took the released connection")
	// errClientGone: the client hung up while its connection was between
	// nodes.
	errClientGone = errors.New("edgeproxy: the client left while its connection was between nodes")
)

// maxHeld bounds what a node may send before FrameAccepted, which is kept
// until then: a greeting, not a stream.
const maxHeld = 64 << 10

// Serve holds client until it or the session ends, and closes it. nil: one
// side closed in good order.
func (h *Holder) Serve(ctx context.Context, client net.Conn) error {
	s := &held{h: h, client: client}
	s.cond = sync.NewCond(&s.mu)
	defer s.end()
	stop := context.AfterFunc(ctx, s.end)
	defer stop()

	up, err := h.Dial(ctx, nil)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.up = up
	s.mu.Unlock()
	go s.fromClient()
	for {
		state, unread, err := s.fromNode(up)
		if state == nil {
			return err
		}
		if up, err = s.rehome(ctx, state, unread); err != nil {
			return err
		}
	}
}

type held struct {
	h      *Holder
	client net.Conn

	mu   sync.Mutex
	cond *sync.Cond
	up   net.Conn // the node's connection; nil between nodes
	// parked: the node asked for the client's input to stop. Nothing is
	// sent to a node, and so nothing more is read from the client, until
	// another node has taken the connection.
	parked     bool
	clientDone bool // the client's side reached its end
	over       bool
}

// end closes both sides, and lets go of whatever waits.
func (s *held) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return
	}
	s.over = true
	_ = s.client.Close()
	if s.up != nil {
		_ = s.up.Close()
	}
	s.cond.Broadcast()
}

// fromClient carries the client's bytes to the node. While the connection
// is parked it holds the one chunk it has read and reads no more, so the
// client's own TCP window is what waits.
func (s *held) fromClient() {
	buf := make([]byte, 16<<10)
	for {
		n, err := s.client.Read(buf)
		if n > 0 && !s.toNode(buf[:n]) {
			return
		}
		if err != nil {
			s.mu.Lock()
			s.clientDone = true
			if s.up != nil && !s.over {
				// The node reads the end of what the client said, and
				// may still answer.
				closeWrite(s.up)
			}
			s.mu.Unlock()
			return
		}
	}
}

func (s *held) toNode(b []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.parked && !s.over {
		s.cond.Wait()
	}
	if s.over || s.up == nil {
		return false
	}
	_ = s.up.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if err := WriteFrame(s.up, FrameData, b); err != nil {
		_ = s.up.Close()
		return false
	}
	return true
}

// fromNode carries a node's frames to the client until the node releases
// the connection (state is then non-nil, if empty) or its side ends.
func (s *held) fromNode(up net.Conn) (state, unread []byte, err error) {
	for {
		typ, payload, err := ReadFrame(up)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return nil, nil, err
		}
		switch typ {
		case FrameData:
			if _, err := s.client.Write(payload); err != nil {
				return nil, nil, err
			}
		case FrameAccepted:
		case FramePark:
			// Under the lock toNode writes under: whatever was read from
			// the client is on its way before the node is told that is
			// all.
			s.mu.Lock()
			s.parked = true
			_ = up.SetWriteDeadline(time.Now().Add(30 * time.Second))
			err := WriteFrame(up, FrameParked, nil)
			s.mu.Unlock()
			if err != nil {
				return nil, nil, err
			}
		case FrameRelease:
			s.mu.Lock()
			parked := s.parked
			s.mu.Unlock()
			st, un, err := ParseRelease(payload)
			if err != nil || !parked {
				return nil, nil, errFrame
			}
			if st == nil {
				st = []byte{}
			}
			return st, un, nil
		default:
			return nil, nil, errFrame
		}
	}
}

// rehome takes a released connection to the next node that accepts it.
// What a node sends before FrameAccepted is kept until then, and dropped
// with a node that never accepts: a refusal is not for a client that has
// been connected all along.
func (s *held) rehome(ctx context.Context, state, unread []byte) (net.Conn, error) {
	began := time.Now()
	wait, retry := s.h.Wait, s.h.Retry
	if wait <= 0 {
		wait = 15 * time.Second
	}
	if retry <= 0 {
		retry = 250 * time.Millisecond
	}
	by := began.Add(wait)

	s.mu.Lock()
	if s.up != nil {
		_ = s.up.Close()
		s.up = nil
	}
	s.mu.Unlock()

	for first := true; ; first = false {
		s.mu.Lock()
		gone, over := s.clientDone, s.over
		s.mu.Unlock()
		switch {
		case over:
			return nil, context.Canceled
		case gone:
			return nil, errClientGone
		case !time.Now().Before(by):
			return nil, ErrNoNode
		}
		if !first {
			select {
			case <-time.After(retry):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		dctx, cancel := context.WithDeadline(ctx, by)
		up, err := s.h.Dial(dctx, state)
		cancel()
		if err != nil {
			continue
		}
		early, ok := s.accepted(up, unread, by)
		if !ok {
			_ = up.Close()
			continue
		}
		for _, b := range early {
			if _, err := s.client.Write(b); err != nil {
				_ = up.Close()
				return nil, err
			}
		}
		_ = up.SetDeadline(time.Time{})
		s.mu.Lock()
		if s.over {
			s.mu.Unlock()
			_ = up.Close()
			return nil, context.Canceled
		}
		s.up, s.parked = up, false
		if s.clientDone {
			closeWrite(up) // it left as the node was taking it
		}
		s.cond.Broadcast()
		s.mu.Unlock()
		if s.h.Moved != nil {
			s.h.Moved(time.Since(began))
		}
		return up, nil
	}
}

// accepted sends a node what the last one left unread and waits for it to
// say the connection reached a handler, returning what it sent before
// that.
func (s *held) accepted(up net.Conn, unread []byte, by time.Time) (early [][]byte, ok bool) {
	_ = up.SetDeadline(by)
	if len(unread) > 0 {
		if err := WriteFrame(up, FrameData, unread); err != nil {
			return nil, false
		}
	}
	size := 0
	for {
		typ, payload, err := ReadFrame(up)
		if err != nil {
			return nil, false
		}
		switch typ {
		case FrameAccepted:
			return early, true
		case FrameData:
			if size += len(payload); size > maxHeld {
				return nil, false
			}
			early = append(early, payload)
		default:
			return nil, false
		}
	}
}

func closeWrite(c net.Conn) {
	switch u := c.(type) {
	case interface{ CloseWrite() error }:
		_ = u.CloseWrite()
	default:
		_ = c.Close()
	}
}
