package irc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
)

// An invitation's code (pause docs/0026): its maker's nick and three
// words, luc-apple-otter-mango, which someone can read off a screen and
// type on a phone. Own links and room links are made as codes; a link
// made before them, 26 of a-z and 2-7 (linkToken), works until it
// expires. A code is kept as a token is, by its hash (link.<hash>), and
// is as secret: never logged, never a fact, never in a reply but ROOM
// LINK's to its maker.
//
// Three words of 1295 are about 31 bits, past the maker's nick, so wrong
// guesses are capped: 10 a day for each identity signing in for the
// first time, and for each account redeeming (takeGuess).

// inviteWordsFile is EFF's short word list 1 (https://www.eff.org/dice),
// CC BY 3.0 US, with "yo-yo" dropped (it has a hyphen, and "yoyo" is on
// the list too): 1295 words of 3 to 5 lowercase letters, sorted, one a
// line. pause embeds the same file, and both pin its SHA-256, so the two
// can't drift.
//
//go:embed invitewords.txt
var inviteWordsFile string

var inviteWords = strings.Split(strings.TrimSuffix(inviteWordsFile, "\n"), "\n")

// inviteCodeShape is a code's shape: a nick (validNick, in lower case),
// then three words. A nick may have '-' in it, and a word can't, so the
// words are the last three parts.
var inviteCodeShape = regexp.MustCompile(`^([a-z][a-z0-9_-]{1,15})-([a-z]{3,5})-([a-z]{3,5})-([a-z]{3,5})$`)

// inviteWord reports whether w is one of the words.
func inviteWord(w string) bool {
	i := sort.SearchStrings(inviteWords, w)
	return i < len(inviteWords) && inviteWords[i] == w
}

// inviteCode reports whether s is an invitation's code, as one is made:
// lower case, a nick and three of the words.
func inviteCode(s string) bool {
	m := inviteCodeShape.FindStringSubmatch(s)
	return m != nil && inviteWord(m[2]) && inviteWord(m[3]) && inviteWord(m[4])
}

// validInvitation reports whether s, in lower case, is an invitation's:
// a code, or a link's token as they were made before codes.
func validInvitation(s string) bool { return linkToken.MatchString(s) || inviteCode(s) }

// newInviteCode makes an invitation's code, for nick, who makes it: its
// three words chosen uniformly, and its hash.
func newInviteCode(nick string) (code, hash string, err error) {
	if !validNick(nick) {
		return "", "", errors.New("irc: an invitation's maker has no nick")
	}
	parts := []string{fold(nick)}
	words := big.NewInt(int64(len(inviteWords)))
	for range 3 {
		i, err := rand.Int(rand.Reader, words)
		if err != nil {
			return "", "", err
		}
		parts = append(parts, inviteWords[i.Int64()])
	}
	code = strings.Join(parts, "-")
	return code, linkHash(code), nil
}

// newLinkEntry makes a code for by, and writes link.<hash>, ld, the
// entry that finds what it is to, only if no link has that code: codes
// are short enough that two could meet, and one mustn't take another's
// place.
func (n *network) newLinkEntry(ctx context.Context, by string, ld linkDoc) (code, hash string, err error) {
	b, _ := json.Marshal(ld)
	for range 3 {
		if code, hash, err = newInviteCode(by); err != nil {
			return "", "", err
		}
		var made bool
		if made, _, err = n.srv.kv.CAS(ctx, n.tenant, clusterNS, linkKey(hash), true, nil, b, linkTTL); err != nil {
			return "", "", err
		}
		if made {
			return code, hash, nil
		}
	}
	return "", "", errContention
}

// Wrong guesses: an invitation looked up that is well formed and finds
// none open. Each identity signing in for the first time (its PASS), and
// each account (ROOM REDEEM), has maxGuesses a day, counted in
// badinv.id.<sha256 of iss|sub> and badinv.acct.<account>, in clusterNS.
// Past them, nothing is looked up: a first sign-in brings no invitation,
// and a redeem is refused.
//
// A lookup takes a guess first (takeGuess), in one change to the count,
// so that lookups at once, on any node, can't pass the cap; a guess that
// wasn't wrong is given back (giveBack). A count that can't be read or
// changed is no guess: nothing is looked up. One that can't be given
// back stays taken. Either way it errs on the side of fewer lookups.

const (
	maxGuesses  = 10             // wrong invitations a day
	guessWindow = 24 * time.Hour // how long a count lasts
)

// guessesDoc is a badinv.* count: guesses taken since Since.
type guessesDoc struct {
	N     int       `json:"n"`
	Since time.Time `json:"since"`
}

func idGuessesKey(iss, sub string) string {
	sum := sha256.Sum256([]byte(iss + "|" + sub))
	return "badinv.id." + hex.EncodeToString(sum[:])
}

func acctGuessesKey(account string) string { return "badinv.acct." + account }

// takeGuess takes one of key's guesses for the day: ok is false if none
// are left. A count a day old starts again. since is when the count it
// was taken from began, for giveBack.
func (n *network) takeGuess(ctx context.Context, key string) (since time.Time, ok bool, err error) {
	now := n.srv.now().UTC()
	d, err := editJSON(ctx, n, key, guessWindow, func(d *guessesDoc, found bool) error {
		if !found || !now.Before(d.Since.Add(guessWindow)) {
			*d = guessesDoc{Since: now}
		}
		if ok = d.N < maxGuesses; !ok {
			return errUnchanged
		}
		d.N++
		return nil
	})
	if err != nil {
		return time.Time{}, false, err
	}
	return d.Since, ok, nil
}

// giveBack returns a guess taken from the count that began at since: the
// invitation was found, or its lookup failed. A count begun again since
// has nothing of it. A failure is only logged, and the guess stays taken.
func (n *network) giveBack(ctx context.Context, key string, since time.Time) {
	_, err := editJSON(ctx, n, key, guessWindow, func(d *guessesDoc, found bool) error {
		if !found || d.N == 0 || !d.Since.Equal(since) {
			return errUnchanged
		}
		d.N--
		return nil
	})
	if err != nil {
		n.srv.log.Warn("irc: giving back an invitation's guess", zap.String("err", err.Error()))
	}
}
