package processor

import (
	"context"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/blob"
	"github.com/loremlabs/thanks-computer/chassis/txcguard"
)

// The reference txco://blob/send leaves names bytes in a store all tenants
// share. Only the op may write it: no rule, no sandboxed op, no remote answer.
func TestSentBlobReferenceCannotBeForged(t *testing.T) {
	for _, p := range []string{blob.SentPath, `_txc.web.send.x`, `_txc.web`, `_txc.web.\send`, `_txc.:web.send`} {
		if txcguard.AuthorMayWrite(p) {
			t.Errorf("an author may write %s", p)
		}
	}
	if _, ok := txcguard.AuthorTarget("@web.send"); ok {
		t.Error("`into = \"@web.send\"` is allowed")
	}
	out := sanitizeAuthorOutput(`{"_txc":{"web":{"send":"sha256:x;1;public","res":{"status":200}}}}`)
	if gjson.Get(out, blob.SentPath).Exists() || gjson.Get(out, "_txc.web.res.status").Int() != 200 {
		t.Errorf("an untrusted answer kept it: %s", out)
	}
}

func TestInCall(t *testing.T) {
	root := rootFrame("http")
	call := newCallFrame(root, "app/_x", "call", "{}", frameCaller{})
	for f, want := range map[*frame]bool{nil: false, root: false, call: true} {
		if got := InCall(context.WithValue(context.Background(), ctxKeyFrame, f)); got != want {
			t.Errorf("InCall(%+v) = %v", f, got)
		}
	}
}
