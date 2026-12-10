package home

import (
	"os"
	"strings"
	"testing"
)

// unwritableTemp makes the next temporary files ones that can be created
// and chmod-ed but not written, as on a full disk: each is reopened
// read-only before it is handed over.
func unwritableTemp(t *testing.T) {
	t.Helper()
	was := createTemp
	createTemp = func(dir, pattern string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			return nil, err
		}
		name := f.Name()
		_ = f.Close()
		return os.Open(name)
	}
	t.Cleanup(func() { createTemp = was })
}

// TestSaveFailedWriteKeepsTheOldCredential: a credential whose write fails
// is an error, and the one already saved is still there, whole. (A failed
// write was once ignored, and the empty file renamed over the credential.)
func TestSaveFailedWriteKeepsTheOldCredential(t *testing.T) {
	h := Home{Dir: t.TempDir()}
	c := testCred(t)
	if err := h.Save(c); err != nil {
		t.Fatal(err)
	}

	unwritableTemp(t)
	changed := c
	changed.Address = "https://elsewhere.example.com"
	if err := h.Save(changed); err == nil {
		t.Error("Save reported success for a credential it could not write")
	}

	got, ok := h.Get(c.ID)
	if !ok {
		t.Fatal("the saved credential is gone, or no longer a usable one")
	}
	if got.Address != c.Address {
		t.Errorf("the saved credential's address is %q, want the old %q", got.Address, c.Address)
	}
	ents, err := os.ReadDir(h.CredentialsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("the failed write left %s behind", e.Name())
		}
	}
}
