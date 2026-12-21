package server

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/loremlabs/thanks-computer/chassis/trace"
)

func TestRunTags(t *testing.T) {
	cases := []struct {
		name, src, raw string
		want           map[string]string
	}{
		{"tcp run names its connection and listener", "tcp",
			`{"_txc":{"rid":"r2","tcp":{"conn":"r1","seq":1,"listener":"irc","host":"irc.example.com"}}}`,
			map[string]string{"tcp.conn": "r1", "about": "irc irc.example.com"}},
		{"web request, query string left out", "http",
			`{"_txc":{"web":{"req":{"method":"GET","host":"www.example.com","url":{"path":"/pricing","full":"https://www.example.com/pricing?_session_id=s3cret","query":{"raw":"_session_id=s3cret"}}}}}}`,
			map[string]string{"about": "GET www.example.com/pricing"}},
		{"web request with no host", "http",
			`{"_txc":{"web":{"req":{"method":"POST","url":{"path":"/push"}}}}}`,
			map[string]string{"about": "POST /push"}},
		{"websocket message", "websocket",
			`{"_txc":{"websocket":{"phase":"message","req":{"host":"chat.example.com","path":"/ws"},"msg":{"text":"hello there"}}}}`,
			map[string]string{"about": "message chat.example.com/ws"}},
		{"irc line to a channel, never its text", "irc",
			`{"_txc":{"irc":{"cmd":"PRIVMSG","target":"#design","text":"what we said","nick":"alice"},"tcp":{"conn":"c1","listener":"irc"}}}`,
			map[string]string{"tcp.conn": "c1", "about": "PRIVMSG #design by alice"}},
		{"irc join", "irc",
			`{"_txc":{"irc":{"cmd":"JOIN","channel":"#lobby","nick":"bob"}}}`,
			map[string]string{"about": "JOIN #lobby by bob"}},
		{"irc room command", "irc",
			`{"_txc":{"irc":{"cmd":"ROOM","verb":"CREATE","channel":"#design","kind":"public","nick":"carol"}}}`,
			map[string]string{"about": "ROOM CREATE #design by carol"}},
		{"irc sign-in", "irc",
			`{"_txc":{"irc":{"cmd":"LOGIN","iss":"https://issuer.example","sub":"s1","nick":"bob"}}}`,
			map[string]string{"about": "LOGIN by bob"}},
		{"mail to several", "lmtp",
			`{"_txc":{"lmtp":{"mail":{"from":"a@example.com"},"rcpt":["b@example.org","c@example.org","d@example.org"]}}}`,
			map[string]string{"about": "a@example.com → b@example.org +2"}},
		{"a bounce has no sender", "lmtp",
			`{"_txc":{"lmtp":{"mail":{"from":""},"rcpt":["b@example.org"]}}}`,
			map[string]string{"about": "b@example.org"}},
		{"cron", "cron", `{"_txc":{"cron":{"job":"_cron","minute":5}}}`,
			map[string]string{"about": "_cron"}},
		{"scheduled", "scheduled", `{"_txc":{"scheduled":{"idempotency_key":"push.bob.m1","payload":{"job":"push"}}}}`,
			map[string]string{"about": "push.bob.m1"}},
		{"dns question", "dns", `{"_txc":{"dns":{"q":{"type":"TXT","name":"_acme-challenge.example.com."}}}}`,
			map[string]string{"about": "TXT _acme-challenge.example.com."}},
		{"a head with no entry", "imap", `{"_txc":{"imap":{"cmd":"SELECT"}}}`, nil},
		{"a request with none of the paths", "http", `{"_txc":{"rid":"r1","src":"http"}}`, nil},
		{"a connection id that is not a string", "tcp", `{"_txc":{"tcp":{"conn":7}}}`, nil},
		{"an empty connection id", "line", `{"_txc":{"tcp":{"conn":""}}}`, nil},
		{"nothing at all", "http", ``, nil},
	}
	for _, c := range cases {
		if got := runTags(c.src, c.raw); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRunTagsAboutIsCut(t *testing.T) {
	path := "/" + strings.Repeat("é", 80)
	got := runTags("http", `{"_txc":{"web":{"req":{"method":"GET","host":"h.example.com","url":{"path":"`+path+`"}}}}}`)["about"]
	if len(got) > trace.MaxTagLen || !utf8.ValidString(got) || !strings.HasPrefix(got, "GET h.example.com/é") {
		t.Errorf("about = %q (%d bytes)", got, len(got))
	}
}
