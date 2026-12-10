package trace

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
)

// Pieces of `_txc` for the equivalence test: every path Scrub edits, in the
// spellings and shapes the heads write, and keys sjson and gjson must escape.
var txcParts = []string{
	`"src":"http"`,
	`"web":{"req":{"headers":{"Authorization":["Bearer t"],"User-Agent":["curl"]}}}`,
	`"web":{"req":{"headers":{"cookie":["s=1"],"X-API-KEY":["k"],"x.auth.token":["dots"],"a\"b":["q"],"Proxy-Authorization":"p"},"cookies":{"s":["1"]}},"res":{"headers":{"Set-Cookie":["s=2"],"content-type":["text/plain"]}}}`,
	`"web":{"req":{"cookies":"str","headers":[]}}`,
	`"web":{"res":{"headers":{"set-cookie":["a"],"SET-COOKIE":["b"],"set-cookie":["dup"]}}}`,
	`"llm":{"headers":{"authorization":"Bearer x","x-auth-token":"y","accept":"*/*"}}`,
	`"lmtp":{"msg":{"raw":"UkFX","html":"<p>","attachments":[{"c":"A"}],"text":"kept"}}`,
	`"lmtp":{"msg":"not an object"}`,
	`"irc":{"cmd":"PRIVMSG","text":"said","topic":"t","reason":"r","res":{"reason":"kept"}}`,
	`"call":{"q":"` + strings.Repeat("c", 300) + `"}`,
	`"_seen":["a->b"]`,
	` "ws" : { "web" : { "req" : { "headers" : { "Cookie" : [ "x" ] } } } } `,
}

var outsideParts = []string{
	`"_packet":"` + strings.Repeat("p", 500) + `"`,
	`"_ask":[{"role":"user","content":"\"_txc\":{\"web\":1}"}]`,
	`"a":1`,
	`"web":{"req":{"headers":{"Authorization":["outside _txc: kept"]}}}`,
}

func randomRecord(r *rand.Rand) []byte {
	var txc []string
	for i, n := 0, r.Intn(5); i < n; i++ {
		txc = append(txc, txcParts[r.Intn(len(txcParts))])
	}
	txcVal := "{" + strings.Join(txc, ",") + "}"
	switch r.Intn(12) {
	case 0:
		txcVal = `"not an object"`
	case 1:
		txcVal = `[` + txcVal + `]`
	case 2:
		txcVal = txcVal[:len(txcVal)-1] + `,}` // invalid inside
	}
	var fields []string
	for i, n := 0, r.Intn(3); i < n; i++ {
		fields = append(fields, outsideParts[r.Intn(len(outsideParts))])
	}
	at := r.Intn(len(fields) + 1)
	fields = append(fields[:at], append([]string{`"_txc":` + txcVal}, fields[at:]...)...)
	if r.Intn(10) == 0 {
		fields = append(fields, `"_txc":{"web":{"req":{"cookies":{"second":1}}}}`) // duplicate key
	}
	doc := "{" + strings.Join(fields, ",") + "}"
	switch r.Intn(15) {
	case 0:
		doc += " trailing"
	case 1:
		doc = doc[:len(doc)-1] // unterminated
	case 2:
		doc = strings.Replace(doc, ",", " ", 1) // a missing comma
	}
	return []byte(doc)
}

func TestScrubMatchesWhole(t *testing.T) {
	r := rand.New(rand.NewSource(20261210))
	for i := 0; i < 50000; i++ {
		in := randomRecord(r)
		keep := bytes.Clone(in)
		want := scrubWhole(bytes.Clone(in))
		got := Scrub(in)
		if !bytes.Equal(got, want) {
			t.Fatalf("iter %d mismatch\nin:   %s\nwant: %s\ngot:  %s", i, keep, want, got)
		}
		if !bytes.Equal(in, keep) {
			t.Fatalf("iter %d: Scrub mutated its input", i)
		}
	}
}

// The usual record must take the `_txc` path, or the speedup is silently gone.
func TestScrubTakesTxc(t *testing.T) {
	for _, in := range [][]byte{[]byte(secretEnvelope), []byte(`{"_packet":"x","_txc":{"src":"http"}}`)} {
		if _, ok := scrubTxc(in); !ok {
			t.Fatalf("scrubTxc declined %s", in)
		}
	}
}

func FuzzScrubMatchesWhole(f *testing.F) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 40; i++ {
		f.Add(randomRecord(r))
	}
	f.Add([]byte(secretEnvelope))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) == 0 {
			return
		}
		keep := bytes.Clone(in)
		want := scrubWhole(bytes.Clone(in))
		got := Scrub(in)
		if !bytes.Equal(got, want) {
			t.Fatalf("mismatch\nin:   %q\nwant: %q\ngot:  %q", keep, want, got)
		}
		if !bytes.Equal(in, keep) {
			t.Fatal("Scrub mutated its input")
		}
	})
}

// A pony envelope's shape: ~250KB before `_txc`, a 57KB call inside it, and
// (in the second case) a header to redact, which costs a copy of the record.
func BenchmarkScrub(b *testing.B) {
	before := `"_packet":[` + strings.Repeat(`{"role":"user","content":"lorem ipsum dolor sit amet"},`, 4500) + `{}]`
	call := `"call":{"q":"` + strings.Repeat("c", 57<<10) + `"}`
	for _, c := range []struct{ name, txc string }{
		{"nothing-to-scrub", `{"_seen":[],` + call + `,"src":"loop"}`},
		{"authorization", `{"_seen":[],` + call + `,"web":{"req":{"headers":{"Authorization":["Bearer x"],"User-Agent":["a"]}}}}`},
	} {
		in := []byte(`{` + before + `,"_txc":` + c.txc + `}`)
		b.Run(c.name+"/whole", func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				scrubWhole(in)
			}
		})
		b.Run(c.name+"/txc", func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				Scrub(in)
			}
		})
	}
}
