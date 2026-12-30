package webbody

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func readAll(t *testing.T, b *Body) []byte {
	t.Helper()
	rc, err := b.Open(context.Background())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return data
}

func TestSpoolHashesAndKeeps(t *testing.T) {
	want := bytes.Repeat([]byte("upload "), 5000)
	b, err := Spool(context.Background(), bytes.NewReader(want), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	sum := sha256.Sum256(want)
	if got := b.Ref(); got.Size != int64(len(want)) || got.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("ref = %+v", got)
	}
	// Two readers at once, each from the start.
	a, c := readAll(t, b), readAll(t, b)
	if !bytes.Equal(a, want) || !bytes.Equal(c, want) {
		t.Fatal("bytes differ")
	}
}

func TestSpoolLimit(t *testing.T) {
	if b, err := Spool(context.Background(), strings.NewReader("12345"), 5); err != nil {
		t.Fatalf("exactly the limit: %v", err)
	} else {
		b.Release()
	}
	before, _ := os.ReadDir(os.TempDir())
	if _, err := Spool(context.Background(), strings.NewReader("123456"), 5); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one over the limit: err = %v", err)
	}
	after, _ := os.ReadDir(os.TempDir())
	if count(after) > count(before) {
		t.Fatal("a refused body left its spool behind")
	}
}

func count(es []os.DirEntry) int {
	n := 0
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "txco-webbody-") {
			n++
		}
	}
	return n
}

// The file lives until the last holder lets go, whichever that is.
func TestReleaseRemovesWithTheLastHolder(t *testing.T) {
	b, err := Spool(context.Background(), strings.NewReader("held"), 0)
	if err != nil {
		t.Fatal(err)
	}
	path := b.path
	b.Retain()  // the run
	b.Release() // the handler returns first
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file went with a holder left: %v", err)
	}
	if got := string(readAll(t, b)); got != "held" {
		t.Fatalf("read %q", got)
	}
	b.Release()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still there after the last release: %v", err)
	}
	if _, err := b.Open(context.Background()); !errors.Is(err, ErrGone) {
		t.Fatalf("open after release: %v", err)
	}
	b.Release() // one too many is harmless
}

// Once stored, the body outlives its local file.
func TestStoredCopyOutlivesTheFile(t *testing.T) {
	b, err := Spool(context.Background(), strings.NewReader("local"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if b.IsStored() {
		t.Fatal("stored before anything stored it")
	}
	b.MarkStored(func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("stored")), nil
	})
	if got := string(readAll(t, b)); got != "local" {
		t.Fatalf("with the file held, read %q", got)
	}
	b.Release()
	if got := string(readAll(t, b)); got != "stored" {
		t.Fatalf("with the file gone, read %q", got)
	}
}

func TestRefFrom(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	ok := `{"_txc":{"web":{"req":{"body_ref":{"size":12,"sha256":"` + sha + `"}}}}}`
	if ref, got := RefFrom(ok); !got || ref.Size != 12 || ref.SHA256 != sha {
		t.Fatalf("ref = %+v, %v", ref, got)
	}
	for name, env := range map[string]string{
		"none":      `{"_txc":{"web":{"req":{}}}}`,
		"a string":  `{"_txc":{"web":{"req":{"body_ref":"` + sha + `"}}}}`,
		"short sha": `{"_txc":{"web":{"req":{"body_ref":{"size":1,"sha256":"abc"}}}}}`,
		"upper sha": `{"_txc":{"web":{"req":{"body_ref":{"size":1,"sha256":"` + strings.ToUpper(sha) + `"}}}}}`,
		"negative":  `{"_txc":{"web":{"req":{"body_ref":{"size":-1,"sha256":"` + sha + `"}}}}}`,
	} {
		if _, got := RefFrom(env); got {
			t.Errorf("%s: accepted", name)
		}
	}
}

// For hands over the context's body only for the reference that names it.
func TestForMatchesTheReference(t *testing.T) {
	b, err := Spool(context.Background(), strings.NewReader("mine"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	env := func(sha string, size int64) string {
		return `{"_txc":{"web":{"req":{"body_ref":{"size":` + itoa(size) + `,"sha256":"` + sha + `"}}}}}`
	}
	ctx := With(context.Background(), b)
	if For(ctx, env(b.ref.SHA256, b.ref.Size)) != b {
		t.Fatal("the named body was not returned")
	}
	if For(ctx, env(strings.Repeat("0", 64), b.ref.Size)) != nil {
		t.Fatal("another hash got this body")
	}
	if For(ctx, `{}`) != nil {
		t.Fatal("an envelope with no reference got the body")
	}
	if For(context.Background(), env(b.ref.SHA256, b.ref.Size)) != nil {
		t.Fatal("a context with no body returned one")
	}
	// A frame that must not read its caller's.
	if From(With(ctx, nil)) != nil {
		t.Fatal("With(nil) left the body in reach")
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}
