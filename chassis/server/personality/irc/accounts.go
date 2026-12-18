package irc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/kv"
)

// Accounts are nicks bound to identities, in the tenant's KV: an identity
// (iss, sub) gets the nick it first asks for, if no one holds it, and
// from then on always that nick, whatever it asks for. The nick is the
// account. The namespaces are the tenant's own, so its rules may read
// them, release a nick, or bind one by hand.
const (
	nsNick = "irc.nick" // <folded nick> → {iss, sub, at}
	nsAcct = "irc.acct" // <hash of iss, sub> → {iss, sub, nick, at}
)

var errNickTaken = errors.New("nick belongs to another identity")

type accounts struct {
	kv  *kv.KV
	now func() time.Time
}

type nickDoc struct {
	Iss string    `json:"iss"`
	Sub string    `json:"sub"`
	At  time.Time `json:"at"`
}

type acctDoc struct {
	Iss  string    `json:"iss"`
	Sub  string    `json:"sub"`
	Nick string    `json:"nick"`
	At   time.Time `json:"at"`
	// By and Via: who invited the identity, and how ("room": by a link to
	// a room), when its first sign-in brought an invitation; written once,
	// with the nick. Empty for one that came in without.
	By  string `json:"by,omitempty"`
	Via string `json:"via,omitempty"`
}

// origin is who invited an identity being bound, and how: acctDoc's By
// and Via. The zero origin is none.
type origin struct{ By, Via string }

// acctKey is a KV key for an identity: an issuer is a URL, and a key
// can't hold '/'.
func acctKey(iss, sub string) string {
	sum := sha256.Sum256([]byte(iss + "\x00" + sub))
	return hex.EncodeToString(sum[:16])
}

// lookup returns the nick bound to (iss, sub); "" when none is.
func (a accounts) lookup(ctx context.Context, tenant, iss, sub string) (string, error) {
	raw, found, err := a.kv.Get(ctx, tenant, nsAcct, acctKey(iss, sub))
	if err != nil || !found {
		return "", err
	}
	var d acctDoc
	if err := json.Unmarshal(raw, &d); err != nil || d.Iss != iss || d.Sub != sub || !validNick(d.Nick) {
		return "", fmt.Errorf("irc: account record for this identity is unreadable")
	}
	return fold(d.Nick), nil
}

// identOf is the identity account (a folded nick) is bound to, as acctKey
// names it; "" when the nick is bound to none.
func (a accounts) identOf(ctx context.Context, tenant, account string) (string, error) {
	raw, found, err := a.kv.Get(ctx, tenant, nsNick, account)
	if err != nil || !found {
		return "", err
	}
	var d nickDoc
	if err := json.Unmarshal(raw, &d); err != nil || d.Iss == "" || d.Sub == "" {
		return "", fmt.Errorf("irc: nick record is unreadable")
	}
	return acctKey(d.Iss, d.Sub), nil
}

// bind binds nick (folded) to (iss, sub), which lookup found unbound, and
// returns the nick bound: nick, or another this identity bound meanwhile
// on another connection. errNickTaken: someone else holds nick. from is
// who invited it, kept in its record; nothing, if another connection's
// bind won.
func (a accounts) bind(ctx context.Context, tenant, iss, sub, nick string, from origin) (string, error) {
	now := a.now().UTC().Truncate(time.Second)
	claim, _ := json.Marshal(nickDoc{Iss: iss, Sub: sub, At: now})
	swapped, cur, err := a.kv.CAS(ctx, tenant, nsNick, nick, true, nil, claim, 0)
	if err != nil {
		return "", err
	}
	if !swapped {
		var held nickDoc
		if json.Unmarshal(cur, &held) != nil || held.Iss != iss || held.Sub != sub {
			return "", errNickTaken
		}
		// Ours already: an earlier bind wrote the nick and not the
		// account. Finish it.
	}
	acct, _ := json.Marshal(acctDoc{Iss: iss, Sub: sub, Nick: nick, At: now, By: from.By, Via: from.Via})
	swapped, cur, err = a.kv.CAS(ctx, tenant, nsAcct, acctKey(iss, sub), true, nil, acct, 0)
	if err != nil {
		return "", err
	}
	if swapped {
		return nick, nil
	}
	// Another connection of this identity bound first, and its nick wins.
	// Release the one this connection claimed (the claim is this
	// identity's, so no one else can hold it), unless it is that one.
	var d acctDoc
	if json.Unmarshal(cur, &d) != nil || d.Iss != iss || d.Sub != sub || !validNick(d.Nick) {
		return "", fmt.Errorf("irc: account record for this identity is unreadable")
	}
	won := fold(d.Nick)
	if won != nick {
		_ = a.kv.Delete(ctx, tenant, nsNick, nick)
	}
	return won, nil
}
