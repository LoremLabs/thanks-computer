package irc

import (
	"strconv"
	"sync"
	"testing"
)

// Lines come out in the order they went in, through the ring's growing
// and wrapping round, and no more than max wait.
func TestSendqKeepsOrderAndItsLimit(t *testing.T) {
	q := newSendq(100)
	next, want := 0, 0
	push := func(k int) {
		for range k {
			if !q.push([]byte(strconv.Itoa(next))) {
				t.Fatalf("push %d refused with %d waiting", next, q.waiting())
			}
			next++
		}
	}
	pop := func(k int) {
		for range k {
			b, ok := q.pop()
			if !ok {
				t.Fatalf("pop %d: nothing waiting", want)
			}
			if string(b) != strconv.Itoa(want) {
				t.Fatalf("pop: got %s, want %d", b, want)
			}
			want++
		}
	}
	push(5)
	pop(3)
	push(20) // grows with the oldest mid-ring
	pop(10)
	push(88) // to max
	if q.waiting() != 100 {
		t.Fatalf("waiting %d, want 100", q.waiting())
	}
	if q.push([]byte("x")) {
		t.Fatal("a line past max was taken")
	}
	pop(100)
	if _, ok := q.pop(); ok {
		t.Fatal("a line came out of an empty queue")
	}
	push(3)
	pop(3)
}

// An idle connection holds nothing for its queue until a line waits, and
// a burst's ring is let go once it is written.
func TestSendqLetsItsMemoryGo(t *testing.T) {
	q := newSendq(1024)
	if q.ring != nil {
		t.Fatal("a new queue holds a ring")
	}
	for i := range 1000 {
		q.push([]byte(strconv.Itoa(i)))
	}
	if len(q.ring) < 1000 {
		t.Fatalf("ring %d for 1,000 lines", len(q.ring))
	}
	for range 1000 {
		q.pop()
	}
	if q.ring != nil {
		t.Fatalf("an empty queue kept a ring of %d", len(q.ring))
	}
	q.push([]byte("a"))
	q.pop()
	if len(q.ring) > sendqKeep {
		t.Fatalf("a small ring of %d", len(q.ring))
	}
}

// Many senders and one writer: each sender's lines arrive in its order,
// and every one arrives once.
func TestSendqUnderSendersAndAWriter(t *testing.T) {
	const senders, each = 8, 2000
	q := newSendq(senders * each)
	var wg sync.WaitGroup
	for s := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				q.push([]byte(strconv.Itoa(s*each + i)))
			}
		}()
	}
	last := make([]int, senders)
	for i := range last {
		last[i] = -1
	}
	got := 0
	for got < senders*each {
		b, ok := q.pop()
		if !ok {
			<-q.ready
			continue
		}
		v, _ := strconv.Atoi(string(b))
		s, i := v/each, v%each
		if i <= last[s] {
			t.Fatalf("sender %d: %d after %d", s, i, last[s])
		}
		last[s] = i
		got++
	}
	wg.Wait()
	if _, ok := q.pop(); ok {
		t.Fatal("a line left over")
	}
}
