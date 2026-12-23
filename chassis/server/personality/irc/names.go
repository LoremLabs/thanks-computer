package irc

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// Names are ASCII and compared case-insensitively (CASEMAPPING=ascii),
// so a nick or channel can't hide a homoglyph, a bidi control or a
// zero-width character: everything outside the grammar is refused.

const (
	nickLen    = 16 // NICKLEN
	channelLen = 50 // CHANNELLEN, '#' included
)

// fold is the ascii casemapping.
func fold(s string) string { return strings.ToLower(s) }

// validNick: a letter, then 1 to 15 of a-z, 0-9, '_' and '-', in either
// case.
func validNick(n string) bool {
	if len(n) < 2 || len(n) > nickLen || !isLetter(n[0]) {
		return false
	}
	for i := 1; i < len(n); i++ {
		if c := n[i]; !isLetter(c) && !isDigit(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// validChannel: '#', then 1 to 49 of a-z, 0-9, '_', '-' and '.'.
func validChannel(c string) bool {
	if len(c) < 2 || len(c) > channelLen || c[0] != '#' {
		return false
	}
	for i := 1; i < len(c); i++ {
		if b := c[i]; !isLetter(b) && !isDigit(b) && b != '_' && b != '-' && b != '.' {
			return false
		}
	}
	return true
}

// validOriginBy is who the stack may say invited a new identity that
// brought no invitation that works (pause docs/0043): an account's nick,
// or a name no account can have, a digit then up to 31 of a-z, 0-9, '_'
// and '-', such as a cohort, the week someone asked to join (202651).
func validOriginBy(s string) bool {
	if validNick(s) {
		return true
	}
	if len(s) > 32 || s == "" || !isDigit(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && !isDigit(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// validVia is how the stack may say a new identity was invited: 1 to 16
// of a-z, such as "waitlist".
func validVia(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

// chanID names a channel in subjects and notebook names: a hash of its
// folded name, so it is safe anywhere and the same on every node.
func chanID(folded string) string {
	sum := sha256.Sum256([]byte(folded))
	return hex.EncodeToString(sum[:8])
}

// formatting are the C0 codes IRC uses for formatting, which a message may
// carry: CTCP (\x01, for /me), bold, colour, monospace, reset, reverse,
// italic, strikethrough, underline.
var formatting = [32]bool{0x01: true, 0x02: true, 0x03: true, 0x0f: true, 0x11: true, 0x16: true, 0x1d: true, 0x1e: true, 0x1f: true}

// cleanText reports why text can't be sent, or "" when it can: it must be
// UTF-8, and free of ESC and every other C0 control and DEL, bar IRC's
// formatting codes (0002 §9; a terminal client must not be steered by
// what someone else typed).
func cleanText(text string) string {
	if !utf8.ValidString(text) {
		return "Messages must be UTF-8"
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c < 0x20 && !formatting[c]) || c == 0x7f {
			return "Control characters aren't allowed"
		}
	}
	return ""
}
