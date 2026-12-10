package attachlink

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWriteFileFailedWriteKeepsTheOldFile: a file whose write fails is an
// error, and what was there before is still there. (A failed write was once
// ignored, and the empty file renamed into place.)
func TestWriteFileFailedWriteKeepsTheOldFile(t *testing.T) {
	dir := t.TempDir()
	if err := writeFile(dir, replyFile, []byte(`{"opc":"old"}`)); err != nil {
		t.Fatal(err)
	}

	// Temporary files that can be created and chmod-ed but not written, as
	// on a full disk: each is reopened read-only before it is handed over.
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

	if err := writeFile(dir, replyFile, []byte(`{"opc":"new"}`)); err == nil {
		t.Error("writeFile reported success for a file it could not write")
	}
	got, err := os.ReadFile(filepath.Join(dir, replyFile))
	if err != nil || string(got) != `{"opc":"old"}` {
		t.Errorf("the file holds %q (err %v), want what was there before", got, err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("the failed write left %d files in the folder, want the one", len(ents))
	}
}
