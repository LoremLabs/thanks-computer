package edgeproxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pires/go-proxyproto"
)

// Custody: an edge that keeps the client's socket.
//
// An edge that terminates TLS already holds the client's connection, and
// opens one of its own to the chassis for it. If the two are tied
// together, the client loses its connection whenever the chassis node
// behind it stops. An edge that takes custody unties them: when a node
// stops, its handler gives the session back, the edge opens a connection
// to another node, and the client never learns of it.
//
// The edge asks for it in the PROXY header it already writes, with one
// more TLV:
//
//	PP2TypeCustody   one byte, the version (1), then the state the last
//	                 handler released, if this connection carries a
//	                 session on (empty for a new one)
//
// With that TLV, what follows the header is not the client's bytes but
// frames, in both directions:
//
//	type (1 byte)   length (3 bytes, big-endian)   payload
//
//	FrameData      either way   the client's bytes, or bytes for it
//	FrameAccepted  to the edge  the connection reached its handler
//	FramePark      to the edge  stop reading the client
//	FrameParked    to chassis   it has stopped, and every byte it read
//	                            has been sent
//	FrameRelease   to the edge  the handler is done with the connection:
//	                            state (2-byte length, then the bytes) and
//	                            then what it read and did not act on
//
// A connection the chassis closes without FrameRelease is over, and the
// edge closes the client's. One it closes before FrameAccepted never
// reached a handler, so nothing was done with the state it carried, and
// the edge may take it to another node. After FrameRelease the edge sends
// the state in the TLV of the next connection it opens, and the unread
// bytes as that connection's first FrameData.
//
// The header is honoured only from the operator's trusted networks, like
// everything else in it (Wrap). The state is a handler's own, and passes
// through the edge: a handler treats it as a claim to check.

// PP2TypeCustody is the TLV an edge that keeps the client's socket adds
// to its PROXY header. It is in the range the PROXY protocol leaves to
// applications.
const PP2TypeCustody proxyproto.PP2Type = 0xE1

// CustodyVersion is the first byte of the TLV's value.
const CustodyVersion = 1

// The frames of a custody stream.
const (
	FrameData     byte = 1
	FrameAccepted byte = 2
	FramePark     byte = 3
	FrameParked   byte = 4
	FrameRelease  byte = 5
)

const (
	// MaxFrame bounds one frame's payload.
	MaxFrame = 1 << 20
	// MaxState bounds the state a handler releases: it rides in a TLV, so
	// a handler keeps what is large itself and releases a reference.
	MaxState = 1024
	// dataChunk is the most Write puts in one frame.
	dataChunk = 32 << 10
)

// ErrParked is what a custody connection's Read returns once the edge has
// said the client's input stopped: every byte the client had sent has been
// read.
var ErrParked = errors.New("parked")

var (
	errFrame    = errors.New("edgeproxy: a frame the custody stream doesn't have")
	errReleased = errors.New("edgeproxy: the connection was released")
)

// CustodyTLV is the TLV an edge adds to its PROXY header to keep the
// client's socket: state is what the last handler released, nil for a new
// connection.
func CustodyTLV(state []byte) (proxyproto.TLV, error) {
	if len(state) > MaxState {
		return proxyproto.TLV{}, fmt.Errorf("edgeproxy: %d bytes of state, and a connection carries at most %d", len(state), MaxState)
	}
	return proxyproto.TLV{Type: PP2TypeCustody, Value: append([]byte{CustodyVersion}, state...)}, nil
}

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxFrame {
		return fmt.Errorf("edgeproxy: a frame of %d bytes; the most is %d", len(payload), MaxFrame)
	}
	b := make([]byte, 4+len(payload))
	putFrameHeader(b, typ, len(payload))
	copy(b[4:], payload)
	_, err := w.Write(b)
	return err
}

// ReadFrame reads one frame whole: for the edge's side, and for tests.
func ReadFrame(r io.Reader) (typ byte, payload []byte, err error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := frameLen(hdr)
	if n > MaxFrame {
		return 0, nil, errFrame
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

// ParseRelease splits a FrameRelease's payload.
func ParseRelease(payload []byte) (state, unread []byte, err error) {
	if len(payload) < 2 {
		return nil, nil, errFrame
	}
	n := int(binary.BigEndian.Uint16(payload))
	if n > MaxState || len(payload) < 2+n {
		return nil, nil, errFrame
	}
	return payload[2 : 2+n], payload[2+n:], nil
}

func putFrameHeader(b []byte, typ byte, n int) {
	b[0], b[1], b[2], b[3] = typ, byte(n>>16), byte(n>>8), byte(n)
}

func frameLen(hdr [4]byte) int { return int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3]) }

// Custody is the chassis side of a custody stream: a connection whose
// Read and Write are the client's bytes, carried in frames, and which can
// be parked and released. One goroutine reads it at a time; Write, Park
// and Release may be called from any.
type Custody struct {
	net.Conn

	// Reading, the reader's own. A deadline may end a Read partway
	// through a frame's header, so what was read of it is kept.
	hdr    [4]byte
	hdrN   int
	left   int  // what is left to read of a FrameData's payload
	parked bool // FrameParked was read: nothing follows it

	wmu      sync.Mutex
	wbuf     []byte
	asked    bool // FramePark was written
	released bool
}

// NewCustody takes a connection past its PROXY header, on which the edge
// asked for custody.
func NewCustody(conn net.Conn) *Custody { return &Custody{Conn: conn} }

func (c *Custody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if c.parked {
			return 0, ErrParked
		}
		if c.left > 0 {
			if len(p) > c.left {
				p = p[:c.left]
			}
			n, err := c.Conn.Read(p)
			c.left -= n
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		n, err := c.Conn.Read(c.hdr[c.hdrN:])
		c.hdrN += n
		if c.hdrN < len(c.hdr) {
			if err != nil {
				return 0, err
			}
			continue
		}
		c.hdrN = 0
		size := frameLen(c.hdr)
		switch {
		case c.hdr[0] == FrameData && size <= MaxFrame:
			c.left = size
		case c.hdr[0] == FrameParked && size == 0:
			c.parked = true
		default:
			return 0, errFrame
		}
	}
}

// Write sends p to the client, in as many frames as it takes.
func (c *Custody) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.released {
		return 0, errReleased
	}
	sent := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > dataChunk {
			chunk = chunk[:dataChunk]
		}
		if err := c.frameLocked(FrameData, chunk); err != nil {
			return sent, err
		}
		sent += len(chunk)
		p = p[len(chunk):]
	}
	return sent, nil
}

// frameLocked writes one frame in one Write, so that frames never
// interleave and a deadline can't end one between its header and its
// payload being handed to the socket.
func (c *Custody) frameLocked(typ byte, payload ...[]byte) error {
	n := 0
	for _, b := range payload {
		n += len(b)
	}
	if n > MaxFrame {
		return fmt.Errorf("edgeproxy: a frame of %d bytes; the most is %d", n, MaxFrame)
	}
	if cap(c.wbuf) < 4+n {
		c.wbuf = make([]byte, 0, 4+n)
	}
	b := c.wbuf[:4]
	putFrameHeader(b, typ, n)
	for _, part := range payload {
		b = append(b, part...)
	}
	_, err := c.Conn.Write(b)
	return err
}

// Accepted tells the edge the connection reached its handler.
func (c *Custody) Accepted() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.frameLocked(FrameAccepted)
}

// Park asks the edge to stop reading the client. Read returns ErrParked
// once the edge has, and everything it read before then has been read
// here. Asking again does nothing.
func (c *Custody) Park(ctx context.Context) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.asked || c.released {
		return nil
	}
	by := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(by) {
		by = d
	}
	_ = c.Conn.SetWriteDeadline(by)
	if err := c.frameLocked(FramePark); err != nil {
		return err
	}
	c.asked = true
	return nil
}

// Release hands the connection back to the edge: state for the next
// handler, and what was read and not acted on, which the next handler
// reads first. It is for the reader, once it has read ErrParked: before
// that the edge may still be sending, and what it sent would be lost.
// Nothing is written to the client after it.
func (c *Custody) Release(state, unread []byte) error {
	if !c.parked {
		return errors.New("edgeproxy: released before the client's input was parked")
	}
	if len(state) > MaxState {
		return fmt.Errorf("edgeproxy: %d bytes of state, and a connection carries at most %d", len(state), MaxState)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.released {
		return errReleased
	}
	var n [2]byte
	binary.BigEndian.PutUint16(n[:], uint16(len(state)))
	_ = c.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := c.frameLocked(FrameRelease, n[:], state, unread); err != nil {
		return err
	}
	c.released = true
	return nil
}

// Released reports whether the connection was handed back.
func (c *Custody) Released() bool {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.released
}

// CloseWrite half-closes toward the edge, which reads the end of what
// this side had to say and does the same toward the client.
func (c *Custody) CloseWrite() error {
	switch u := c.Conn.(type) {
	case interface{ CloseWrite() error }:
		return u.CloseWrite()
	case interface{ TCPConn() (*net.TCPConn, bool) }:
		if t, ok := u.TCPConn(); ok {
			return t.CloseWrite()
		}
	}
	return errors.ErrUnsupported
}
