package jsonx

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
)

// Documents for the one-key descent: `_txc` as an object in many positions
// and shapes, and the cases the gates must send back to the chain (not an
// object, missing, invalid inside, a failing set).
var underDocs = []string{
	`{"_txc":{"fuel_used":10,"ttl":3,"_seen":["a"]}}`,
	`{"big":"` + strings.Repeat("x", 300) + `","_txc":{"fuel_used":1,"ttl":2,"_seen":[],"call":{"a":[1,2,{"b":null}]}},"after":[1,2,3]}`,
	`{"_txc":{"_seen":["a->b"],"call":{"x":"` + strings.Repeat("y", 200) + `"},"fuel_used":5,"ttl":9},"z":1}`,
	`{ "a" : 1 , "_txc" : { "fuel_used" : 1 , "ttl" : [ 1 , 2 ] , "web" : { "res" : { "headers" : { } } } } }`,
	`{"_txc":{}}`,
	`{"_txc":{"l":[1,2,3],"s":"str","n":null,"o":{"p":{"q":1}}}}`,
	`{"_txc":{"a":1},"_txc":{"a":2}}`,                    // duplicate key: first wins in both
	`{"_txc":{"a":1,"a":2}}`,                             // duplicate inside
	`{"_txc":"not an object"}`,                           // gate: not an object
	`{"_txc":[1,2]}`,                                     // gate: an array
	`{"other":{"fuel_used":1}}`,                          // gate: key missing
	`{"_txc":{"a":1,}}`,                                  // gate: invalid inside
	`{"_txc":{"a":1}} trailing garbage`,                  // invalid outside, valid value
	`{"x":[1,2,"]}",{"_txc":0}],"_txc":{"a":{"b":"c"}}}`, // brackets in strings before
	`{"x":"\"_txc\":{}","_txc":{"a":1}}`,                 // key text inside a string before
	`{"x":1 "_txc":{"a":1}}`,                             // missing comma before
	`{"_txc":{"a":"é🎈","b":"esc\"ape\\"}}`,
	`{"_txc":{"a":1}`, // unterminated
	`{}`,
	``,
}

var underPaths = []string{
	"_txc.fuel_used", "_txc.ttl", "_txc._seen", "_txc.call", "_txc.allowance",
	"_txc.a", "_txc.a.b", "_txc.l.1", "_txc.l.7", "_txc.l.-1", "_txc.l.x",
	"_txc.s.x", "_txc.n.x", "_txc.o.p.q", "_txc.o.p.r", "_txc.web.res.headers.location",
	"_txc.web.res.status", "_txc.new.deep.key", "_txc.0", "_txc.ttl.0",
	"other.fuel_used", "z", "_txc",
}

var underVals = append([]any{
	[]string{"a->b", "c<d", "e&f"},
	json.RawMessage(`["x->y"]`),
	json.RawMessage(`[]`),
	RawJSON(`["x-\u003ey","z"]`),
	RawJSON(`{"name":"pony","fuel":10}`),
	RawJSON(`[]`),
	make(chan int), // fails to marshal: the chain poisons the document
}, builderValPool...)

func TestSetManyUnderMatchesChain(t *testing.T) {
	r := rand.New(rand.NewSource(20261210))
	for i := 0; i < 60000; i++ {
		doc := underDocs[r.Intn(len(underDocs))]
		n := 1 + r.Intn(4)
		sets := make([]PathVal, 0, n)
		// Mostly one-key sets (the descent's case), sometimes mixed.
		mixed := r.Intn(5) == 0
		for j := 0; j < n; j++ {
			p := underPaths[r.Intn(len(underPaths))]
			if !mixed {
				for !strings.HasPrefix(p, "_txc.") {
					p = underPaths[r.Intn(len(underPaths))]
				}
			}
			sets = append(sets, PathVal{Path: p, Val: underVals[r.Intn(len(underVals))]})
		}
		want := setManyChain(doc, sets)
		got := SetMany(doc, sets)
		if got != want {
			t.Fatalf("iter %d SetMany mismatch\ndoc:  %q\nsets: %+v\nwant %q\ngot  %q", i, doc, sets, want, got)
		}
	}
}

// The budget re-stamp must take the descent, or the speedup is silently gone.
func TestSetManyUnderTakesTheBudgetShape(t *testing.T) {
	doc := `{"_packet":"` + strings.Repeat("p", 1000) + `","_txc":{"_seen":["a->b"],"call":{"x":1},"fuel_used":5,"ttl":9,"allowance":{"name":"n"}}}`
	sets := []PathVal{
		{Path: "_txc.fuel_used", Val: int64(6)},
		{Path: "_txc.ttl", Val: int64(8)},
		{Path: "_txc._seen", Val: RawJSON(`["a-\u003eb","b-\u003ec"]`)},
		{Path: "_txc.allowance", Val: map[string]any{"name": "n", "fuel": 10}},
	}
	got, ok := setManyUnder(doc, sets, false)
	if !ok {
		t.Fatal("setManyUnder declined the budget shape")
	}
	if want := setManyChain(doc, sets); got != want {
		t.Fatalf("mismatch\nwant %q\ngot  %q", want, got)
	}
}

// A list handed over already encoded (each element json.Marshal'd, joined)
// is written as sjson.Set writes the list itself, for both value types.
func TestPreEncodedListMatchesMarshal(t *testing.T) {
	keys := []string{"www/1000->www/1100", "a<b&c", `q"uote`, "uni é"}
	enc := "["
	for i, k := range keys {
		b, _ := json.Marshal(k)
		if i > 0 {
			enc += ","
		}
		enc += string(b)
	}
	enc += "]"
	for _, doc := range []string{`{"_txc":{"_seen":[]}}`, `{"_txc":{}}`, `{}`} {
		want := setManyChain(doc, []PathVal{{Path: "_txc._seen", Val: keys}})
		for _, v := range []any{RawJSON(enc), json.RawMessage(enc)} {
			if got := SetMany(doc, []PathVal{{Path: "_txc._seen", Val: v}}); got != want {
				t.Fatalf("%T on %s:\nwant %q\ngot  %q", v, doc, want, got)
			}
		}
	}
}

// FuzzSetManyUnder runs arbitrary documents (valid or not) against the chain.
func FuzzSetManyUnder(f *testing.F) {
	for _, d := range underDocs {
		f.Add(d, []byte{0, 1, 2, 3, 4, 5})
	}
	f.Fuzz(func(t *testing.T, doc string, tape []byte) {
		var sets []PathVal
		for i := 0; i+1 < len(tape) && len(sets) < 6; i += 2 {
			sets = append(sets, PathVal{
				Path: underPaths[int(tape[i])%len(underPaths)],
				Val:  underVals[int(tape[i+1])%len(underVals)],
			})
		}
		want := setManyChain(doc, sets)
		got := SetMany(doc, sets)
		if got != want {
			t.Fatalf("mismatch\ndoc:  %q\nsets: %+v\nwant %q\ngot  %q", doc, sets, want, got)
		}
	})
}
