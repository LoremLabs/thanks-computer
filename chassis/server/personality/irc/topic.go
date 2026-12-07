package irc

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/loremlabs/thanks-computer/chassis/kv"
)

// A channel's topic is a last-writer-wins register. Each change is an
// entry in the channel's log, so that every node delivers it in order with
// what is said; the current topic is also kept in KV (`_txc.irc`
// topic.<chan id>, no TTL), since the log forgets after --irc-history-ttl
// and a node needs the topic the moment a channel first has a member
// there. Two changes made at once are settled the same way everywhere: the
// later At wins, in KV and on delivery.
//
// A change is written to KV before it is appended. A node setting the
// channel up reads the log's head first and KV second, so it either sees
// the new topic in KV or delivers the entry: never neither.

const topicLen = 390 // TOPICLEN, in bytes

// topicDoc is a channel's topic, as the log and KV keep it. An empty Text
// is a topic cleared.
type topicDoc struct {
	Text   string    `json:"text"`
	Setter string    `json:"setter"`
	At     time.Time `json:"at"`
}

// newer reports whether t supersedes than: later, or at the same instant,
// greater, so every node settles a tie the same way.
func (t topicDoc) newer(than topicDoc) bool {
	if !t.At.Equal(than.At) {
		return t.At.After(than.At)
	}
	if t.Setter != than.Setter {
		return t.Setter > than.Setter
	}
	return t.Text > than.Text
}

// truncTopic shortens text to TOPICLEN bytes without splitting a character.
func truncTopic(text string) string {
	if len(text) <= topicLen {
		return text
	}
	text = text[:topicLen]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text
}

type topics struct {
	kv *kv.KV
}

func topicKey(chanID string) string { return "topic." + chanID }

// get reads a channel's current topic; the zero doc if none was ever set.
func (t topics) get(ctx context.Context, tenant, chanID string) (topicDoc, error) {
	raw, found, err := t.kv.Get(ctx, tenant, clusterNS, topicKey(chanID))
	if err != nil || !found {
		return topicDoc{}, err
	}
	var d topicDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return topicDoc{}, err
	}
	return d, nil
}

// put stores d as the channel's topic unless a newer one is there already.
func (t topics) put(ctx context.Context, tenant, chanID string, d topicDoc) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	key := topicKey(chanID)
	for range 5 {
		cur, found, err := t.kv.Get(ctx, tenant, clusterNS, key)
		if err != nil {
			return err
		}
		if found {
			var c topicDoc
			if json.Unmarshal(cur, &c) == nil && !d.newer(c) {
				return nil
			}
		}
		swapped, _, err := t.kv.CAS(ctx, tenant, clusterNS, key, !found, cur, b, 0)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return errors.New("irc: the topic kept changing underneath this write")
}
