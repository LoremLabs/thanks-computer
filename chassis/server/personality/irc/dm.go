package irc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/notebook"
)

// Direct messages: PRIVMSG and NOTICE to a nick.
//
// Each pair of accounts has one conversation with a log of its own (a
// notebook, dm/<id>, beside the channels'). So a direct message gets a
// seq, a msgid and history as a channel message does, and the same
// sequencer orders it and fills its gaps. A node holds a conversation
// while either of its accounts has a connection here, and delivers it to
// both accounts' connections here: the recipient's, and the sender's
// others.
//
// Which conversations an account has is its peer index in KV (`_txc.irc`
// dm.<account>). The index is written once per pair, on its first
// message, and read when the account's first connection here registers:
// never per message. A node keeps what it read, and what it has seen
// since, as each account's peers.

// maxPeers bounds an account's conversations: its index is one KV value.
const maxPeers = 1000

var errTooManyPeers = errors.New("irc: too many conversations")

// person is one account's connections here, and its peers as far as this
// node knows.
type person struct {
	clients map[*client]struct{}
	peers   map[string]bool
	loaded  bool // peers were read from the index
}

// convo is one conversation's state on this node: its sequencer.
type convo struct {
	net  *network
	id   string
	a, b string // its two accounts, a < b

	mu sync.Mutex
	seqr
}

type peersDoc struct {
	Peers []string `json:"peers"`
}

// convoID names the conversation between two accounts: the same whoever
// asks, safe in a notebook name and a msgid (no '-').
func convoID(x, y string) string {
	if y < x {
		x, y = y, x
	}
	sum := sha256.Sum256([]byte(x + "\x00" + y))
	return hex.EncodeToString(sum[:8])
}

func peersKey(account string) string { return "dm." + account }

// convoLocked is the conversation between x and y, set up here if need
// be (not yet started: see startLocked). Under n.mu.
func (n *network) convoLocked(x, y string) *convo {
	id := convoID(x, y)
	if cv := n.convos[id]; cv != nil {
		return cv
	}
	a, b := x, y
	if b < a {
		a, b = b, a
	}
	cv := &convo{net: n, id: id, a: a, b: b}
	cv.seqr = newSeqr(n.srv, &cv.mu, dmRef(n.tenant, id), "a conversation's", cv.deliverLocked)
	n.convos[id] = cv
	return cv
}

// deliverLocked sends one logged message to both accounts' connections
// here. The connection that sent it hears it only with echo-message. A
// message's deletion is said to them too; anything else is passed over.
func (cv *convo) deliverLocked(e notebook.Entry) {
	switch e.Type {
	case typePrivmsg, typeNotice:
	case typeRedact:
		cv.redactLocked(e)
		return
	case typeUnfurl:
		cv.unfurlLocked(e)
		return
	case typeReact:
		cv.reactLocked(e)
		return
	default:
		return
	}
	var s said
	if json.Unmarshal(e.Data, &s) != nil || s.To == "" {
		return
	}
	id := msgid(cv.id, cv.gen, e.Seq)
	for _, m := range cv.net.clientsOf(cv.a, cv.b) {
		if !m.hearsDM(cv.id) || !m.hears(s) {
			continue
		}
		m.sendSaid(s.To, e, s, id, "")
	}
}

// clientsOf lists the accounts' registered connections here.
func (n *network) clientsOf(accounts ...string) []*client {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []*client
	for _, a := range accounts {
		if p := n.people[a]; p != nil {
			for c := range p.clients {
				out = append(out, c)
			}
		}
	}
	return out
}

// goneLocked forgets c. If it was its account's last connection here,
// the conversations nobody else here is in are dropped, and returned for
// the caller to stop once it has let go of n.mu. Under n.mu.
func (n *network) goneLocked(c *client) []*convo {
	p := n.people[c.account]
	if p == nil {
		return nil
	}
	delete(p.clients, c)
	if len(p.clients) > 0 {
		return nil
	}
	delete(n.people, c.account)
	var stop []*convo
	for id, cv := range n.convos {
		if (cv.a == c.account || cv.b == c.account) && n.people[cv.a] == nil && n.people[cv.b] == nil {
			delete(n.convos, id)
			stop = append(stop, cv)
		}
	}
	return stop
}

// readPeers reads an account's peer index.
func (n *network) readPeers(ctx context.Context, account string) ([]string, error) {
	raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, peersKey(account))
	if err != nil || !found {
		return nil, err
	}
	var d peersDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, errors.New("irc: a peer index is unreadable")
	}
	return d.Peers, nil
}

// addPeer adds peer to owner's index, unless it is there already.
func (n *network) addPeer(ctx context.Context, owner, peer string) error {
	key := peersKey(owner)
	for range 5 {
		raw, found, err := n.srv.kv.Get(ctx, n.tenant, clusterNS, key)
		if err != nil {
			return err
		}
		var d peersDoc
		if found && json.Unmarshal(raw, &d) != nil {
			return errors.New("irc: a peer index is unreadable")
		}
		if slices.Contains(d.Peers, peer) {
			return nil
		}
		if len(d.Peers) >= maxPeers {
			return errTooManyPeers
		}
		d.Peers = append(d.Peers, peer)
		next, _ := json.Marshal(d)
		swapped, _, err := n.srv.kv.CAS(ctx, n.tenant, clusterNS, key, !found, raw, next, 0)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return errors.New("irc: a peer index kept changing")
}

// loadPeers reads an account's peer index when its first connection here
// registers, and starts its conversations after what their logs hold
// now, as a JOIN starts a channel. If the read fails, conversations start
// from whatever arrives (receive).
func (n *network) loadPeers(ctx context.Context, account string) {
	peers, err := n.readPeers(ctx, account)
	if err != nil {
		n.srv.log.Warn("irc: reading an account's conversations", zap.String("err", err.Error()))
		return
	}
	n.mu.Lock()
	p := n.people[account]
	if p == nil {
		n.mu.Unlock()
		return
	}
	cvs := make([]*convo, 0, len(peers))
	for _, q := range peers {
		p.peers[q] = true
		cvs = append(cvs, n.convoLocked(account, q))
	}
	p.loaded = true
	n.mu.Unlock()

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, cv := range cvs {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			cv.mu.Lock()
			defer cv.mu.Unlock()
			if cv.next != 0 {
				return
			}
			if err := cv.startLocked(ctx); err != nil {
				n.srv.log.Warn("irc: reading a conversation's head", zap.String("err", err.Error()))
			}
		}()
	}
	wg.Wait()
}

// knows reports whether peer is an account, and whether account has no
// conversation with it yet (first). It reads KV only when this node
// doesn't already know them to have one.
func (n *network) knows(ctx context.Context, account, peer string) (exists, first bool, err error) {
	n.mu.Lock()
	p := n.people[account]
	known := p != nil && p.peers[peer]
	n.mu.Unlock()
	if known {
		return true, false, nil
	}
	_, found, err := n.srv.kv.Get(ctx, n.tenant, nsNick, peer)
	if err != nil || !found {
		return false, false, err
	}
	peers, err := n.readPeers(ctx, account)
	if err != nil {
		return false, false, err
	}
	return true, !slices.Contains(peers, peer), nil
}

// open is the conversation between account and peer, started here, about
// to take a message from this node: on its first, both indexes list the
// pair first. The peer's goes first: first is read from the sender's, so
// if the second write fails, the next message is a first again and mends
// both.
func (n *network) open(ctx context.Context, account, peer string, first bool) (*convo, error) {
	if first {
		if err := n.addPeer(ctx, peer, account); err != nil {
			return nil, err
		}
		if err := n.addPeer(ctx, account, peer); err != nil {
			return nil, err
		}
	}
	n.mu.Lock()
	if p := n.people[account]; p != nil {
		p.peers[peer] = true
	}
	if q := n.people[peer]; q != nil {
		q.peers[account] = true
	}
	cv := n.convoLocked(account, peer)
	n.mu.Unlock()
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if cv.next == 0 {
		if err := cv.startLocked(ctx); err != nil {
			return nil, err
		}
	}
	return cv, nil
}

// publishDM tells the other nodes what was just appended to a
// conversation.
func (n *network) publishDM(cv *convo, res notebook.AppendResult, typ string, data []byte) {
	cl := n.srv.cl
	if cl == nil {
		return
	}
	b, _ := json.Marshal(frame{Kind: frameDM, Inst: cl.inst, Conv: cv.id, Peers: []string{cv.a, cv.b},
		Gen: res.Generation, Seq: res.Seq, At: res.At, Type: typ, Data: data})
	cl.relay.Publish(n.tenant, b)
}

// receiveDM takes a conversation's entry another node appended. A
// conversation not held here yet starts with it, if either account is
// here: from the log's first entry when it is new to them since their
// index was read (so everything in it is news, and a lost frame is read
// back), or else from this entry.
func (n *network) receiveDM(fr frame) {
	if len(fr.Peers) != 2 || convoID(fr.Peers[0], fr.Peers[1]) != fr.Conv {
		return
	}
	a, b := fr.Peers[0], fr.Peers[1]
	n.mu.Lock()
	pa, pb := n.people[a], n.people[b]
	if pa == nil && pb == nil {
		n.mu.Unlock()
		return
	}
	fresh := (pa != nil && pa.loaded && !pa.peers[b]) || (pb != nil && pb.loaded && !pb.peers[a])
	if pa != nil {
		pa.peers[b] = true
	}
	if pb != nil {
		pb.peers[a] = true
	}
	cv := n.convoLocked(a, b)
	n.mu.Unlock()

	cv.mu.Lock()
	defer cv.mu.Unlock()
	if cv.next == 0 {
		if fresh {
			cv.startAtLocked(notebook.Head{}, false)
		} else {
			cv.gen, cv.next = fr.Gen, fr.Seq
		}
	}
	cv.offerLocked(fr.Gen, notebook.Entry{Seq: fr.Seq, At: fr.At, Type: fr.Type, Data: fr.Data})
}

// resyncDMs re-reads what the relay may have lost: each local account's
// index, for conversations begun since it was read whose every frame was
// lost, and every conversation's log beyond what was delivered.
func (n *network) resyncDMs(ctx context.Context) {
	n.mu.Lock()
	accounts := make([]string, 0, len(n.people))
	for a := range n.people {
		accounts = append(accounts, a)
	}
	n.mu.Unlock()
	for _, a := range accounts {
		peers, err := n.readPeers(ctx, a)
		if err != nil {
			continue
		}
		n.mu.Lock()
		p := n.people[a]
		var fresh []*convo
		for _, q := range peers {
			if p != nil && p.loaded && !p.peers[q] {
				p.peers[q] = true
				fresh = append(fresh, n.convoLocked(a, q))
			}
		}
		n.mu.Unlock()
		for _, cv := range fresh {
			cv.mu.Lock()
			if cv.next == 0 {
				cv.startAtLocked(notebook.Head{}, false)
			}
			cv.mu.Unlock()
		}
	}
	n.mu.Lock()
	cvs := make([]*convo, 0, len(n.convos))
	for _, cv := range n.convos {
		cvs = append(cvs, cv)
	}
	n.mu.Unlock()
	for _, cv := range cvs {
		cv.catchUp(ctx)
	}
}
