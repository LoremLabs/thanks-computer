package websocket

import (
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/attach"
)

// This file is the attached-transport frame path (D1, D3, D6, D11). Once a
// message run binds a resource to the session — a PTY via
// workspace://<name>/attach, or a workspace-local service via
// workspace://<name>/connect — the session stops running the stack per
// frame: inbound binary is the resource's input, inbound text is a typed
// control envelope, and a pump goroutine carries the resource's output
// back out. Nothing here knows which kind it is pumping: the Conn does.
// The binding lives in processor.Unit.Attachments; the session holds a
// pointer to the one that is its own.

// maybeAttach is called after each message run. If that run bound a PTY to
// this session (and no pump is running yet), the session goes into attached
// mode and the pump starts. Idempotent and cheap on the common path (one
// registry lookup, no attachment → return).
func (s *session) maybeAttach() {
	if s.c.pu.Attachments == nil || s.attachment.Load() != nil {
		return
	}
	att, ok := s.c.pu.Attachments.Lookup(s.tenant, s.id)
	if !ok {
		return
	}
	s.attachment.Store(att)
	s.startPump(att)
}

// handleAttachedFrame processes one inbound frame while attached, in the
// reader goroutine — NOT through the 16-deep inbound queue, whose overflow
// closes the session (A4). One reader means ordering is preserved for free,
// and a slow PTY applies real backpressure through TCP.
func (s *session) handleAttachedFrame(att *attach.Attachment, typ MessageType, data []byte) {
	s.touch()
	if typ == MessageBinary {
		att.BytesIn.Add(int64(len(data)))
		if _, err := att.Conn.Write(data); err != nil {
			// The process is gone; the pump's read will end the session.
			s.c.pu.Logger.Debug("websocket attached write failed",
				zap.String("sid", s.id), zap.String("err", err.Error()))
		}
		return
	}
	// Text is a control envelope: {"type":"resize"|"signal"|"detach", ...}.
	var ctl struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &ctl); err != nil || ctl.Type == "" {
		_ = s.send(s.ctx, MessageText, []byte(`{"type":"error","error":"control frame must be JSON with a type"}`))
		return
	}
	// detach is the personality's own. Every other type is the resource's
	// to know: a terminal has resize and signal, another kind has its own,
	// and each refuses what it doesn't have.
	if ctl.Type == attach.ControlDetach {
		s.detach("client detached")
		return
	}
	if err := att.Conn.Control(att.Context(), ctl.Type, data); err != nil {
		_ = s.send(s.ctx, MessageText, errorFrame(err.Error()))
	}
}

// errorFrame is the status frame for a control the resource refused.
func errorFrame(msg string) []byte {
	b, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Error string `json:"error"`
	}{"error", msg})
	return b
}

// startPump carries the resource's output to the client: read the binding,
// write a frame, forever — until the process ends (EOF) or the attachment
// is closed. Backpressure copies the streaming shape (D11): a bounded
// read, a blocking write whose deadline (--websocket-write-timeout) closes
// a client too slow to drain. Every write touches liveness (s.send does),
// so the idle timeout never fires on a session that is only receiving
// output — a human watching a build.
//
// Writes go on the session's context, not the attachment's: an attachment
// that ends while a write is under way (a detach, an expiry, its owner
// taking it back) must not cancel that write, because a cancelled write
// closes the socket, and what the client is owed then is the exit frame
// and a clean close. What was read but not yet sent when it ended is
// dropped: the client is no longer entitled to it.
func (s *session) startPump(att *attach.Attachment) {
	s.c.wg.Add(1)
	go func() {
		defer s.c.wg.Done()
		// Acknowledge the live binding before any resource byte. A PTY
		// speaks at once, but a service may wait for the client (RFB is the
		// exception — its server greets first), so without this a client
		// cannot know when it is safe to send. A client that keys off the
		// first output byte instead (the terminal page) ignores it.
		_ = s.send(s.ctx, MessageText, []byte(`{"type":"attached"}`))
		read := streamReader(att.Conn)
		if fc, ok := att.Conn.(attach.FrameConn); ok {
			read = func() (MessageType, []byte, error) {
				text, data, err := fc.ReadFrame()
				if text {
					return MessageText, data, err
				}
				return MessageBinary, data, err
			}
		}
		for {
			typ, frame, rerr := read()
			if len(frame) > 0 && !att.Closed() {
				att.BytesOut.Add(int64(len(frame)))
				switch werr := s.send(s.ctx, typ, frame); {
				case werr == nil:
				case errors.Is(werr, ErrMessageTooLarge):
					// Nothing was written and the socket is whole: end the
					// binding, and say so, rather than stop pumping in silence.
					att.Close("frame too large")
					s.pumpEnd(att)
					return
				default:
					return // the client is gone; send already closed the session
				}
			}
			if rerr != nil {
				s.pumpEnd(att)
				return
			}
		}
	}()
}

// streamReader reads a byte stream's output in pieces of up to 32 KiB,
// each sent as one binary frame.
func streamReader(conn attach.Conn) func() (MessageType, []byte, error) {
	buf := make([]byte, 32*1024)
	return func() (MessageType, []byte, error) {
		n, err := conn.Read(buf)
		if n == 0 {
			return MessageBinary, nil, err
		}
		frame := make([]byte, n)
		copy(frame, buf[:n])
		return MessageBinary, frame, err
	}
}

// pumpEnd runs once the binding's output is exhausted. Why it ended decides
// what the client is told and whether the socket lives:
//
//   - detach: the client asked; the process is already cancelled and the
//     lease released; the socket returns to ordinary per-message runs.
//   - expiry: max_duration passed; an {"type":"expired"} frame, then the exit.
//   - process exit: the last output flushed; {"type":"exit","code":N}, close 1000.
//     A resource that knows why it ended (attach.ExitReasoner) adds
//     "reason" to that frame.
func (s *session) pumpEnd(att *attach.Attachment) {
	s.c.detachUnbind(s.tenant, s.id, att)
	if att.Reason() == "client detached" {
		// The client asked: take the binding off the session, so the reader
		// stops treating frames as the resource's and the socket is usable
		// again.
		s.attachment.CompareAndSwap(att, nil)
		return
	}
	// Every other end closes the socket, and until it has, the session
	// stays attached: a frame still on its way in was meant for the
	// resource, and with the resource gone it is dropped. It must never
	// become a run of the stack, whose trace would then hold it.
	if s.closed.Load() {
		return // teardown already decided the socket's fate
	}
	exit, _ := att.Conn.Wait()
	if att.Reason() == "expired" {
		_ = s.send(s.ctx, MessageText, []byte(`{"type":"expired"}`))
	}
	frame := fmt.Sprintf(`{"type":"exit","code":%d}`, exit)
	if er, ok := att.Conn.(attach.ExitReasoner); ok {
		if why := er.ExitReason(); why != "" {
			b, _ := json.Marshal(struct {
				Type   string `json:"type"`
				Code   int    `json:"code"`
				Reason string `json:"reason"`
			}{"exit", exit, why})
			frame = string(b)
		}
	}
	_ = s.send(s.ctx, MessageText, []byte(frame))
	s.closeWith(1000, "process exited", initiatorChassis)
}

// detach ends the current attachment without closing the socket: the
// process is cancelled and the lease released, and the socket returns to
// ordinary per-message stack runs (D6). The pump reads EOF next and runs
// pumpEnd, which clears the session's pointer.
func (s *session) detach(reason string) {
	att := s.attachment.Load()
	if att == nil {
		return
	}
	s.c.detachUnbind(s.tenant, s.id, att)
	att.Close(reason)
}

// teardownAttachment is called from finish(): end any binding so the
// process dies with the socket. Distinct reason so the pump does not try to
// write an exit frame down a closing socket.
func (s *session) teardownAttachment() {
	if att := s.attachment.Load(); att != nil {
		s.c.detachUnbind(s.tenant, s.id, att)
		att.Close("session closed")
		return
	}
	// A binding the session never took up: made by a run that was still
	// going when the socket closed, or ended before the run did. Nothing
	// else knows it is there.
	if s.c.pu.Attachments != nil {
		if att, ok := s.c.pu.Attachments.Unbind(s.tenant, s.id); ok {
			att.Close("session closed")
		}
	}
}

// detachUnbind removes the session's attachment from the registry once,
// whether or not it has been closed: one that ended from outside the
// session (expiry, its owner) is closed before the pump gets here.
func (c *Controller) detachUnbind(_, _ string, att *attach.Attachment) {
	if c.pu.Attachments == nil {
		return
	}
	c.pu.Attachments.UnbindIf(att)
}

// Attached reports whether the session currently holds a PTY (used to
// refuse txco://websocket/send racing the pump — D5).
func (s *session) Attached() bool { return s.attachment.Load() != nil }
