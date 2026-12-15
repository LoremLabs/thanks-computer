package irc

import "sync"

// sendq is a connection's send queue: the lines waiting for its writer,
// in order, at most max of them. It is a ring that grows as lines wait
// and is let go once they are written, so an idle connection holds
// almost nothing for it. A channel of the same depth would hold its
// whole buffer from the connect on: about 24 KiB a connection at 1,024.
type sendq struct {
	mu    sync.Mutex
	ring  [][]byte
	head  int // the oldest line's slot
	n     int // lines waiting
	max   int
	ready chan struct{} // a line may be waiting: one signal, however many
}

const (
	sendqFirst = 8  // the ring's first size
	sendqKeep  = 16 // the largest ring kept once empty
)

func newSendq(max int) *sendq {
	return &sendq{max: max, ready: make(chan struct{}, 1)}
}

// push adds a line, unless max are waiting already.
func (q *sendq) push(b []byte) bool {
	q.mu.Lock()
	if q.n >= q.max {
		q.mu.Unlock()
		return false
	}
	if q.n == len(q.ring) {
		q.grow()
	}
	q.ring[(q.head+q.n)%len(q.ring)] = b
	q.n++
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return true
}

// grow doubles the ring, up to max, keeping the lines in order.
func (q *sendq) grow() {
	size := min(max(sendqFirst, 2*len(q.ring)), q.max)
	ring := make([][]byte, size)
	for i := 0; i < q.n; i++ {
		ring[i] = q.ring[(q.head+i)%len(q.ring)]
	}
	q.ring, q.head = ring, 0
}

// pop takes the oldest line waiting, if there is one.
func (q *sendq) pop() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.n == 0 {
		return nil, false
	}
	b := q.ring[q.head]
	q.ring[q.head] = nil
	q.head = (q.head + 1) % len(q.ring)
	q.n--
	if q.n == 0 {
		q.head = 0
		if len(q.ring) > sendqKeep {
			q.ring = nil
		}
	}
	return b, true
}

// waiting is how many lines are waiting.
func (q *sendq) waiting() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.n
}
