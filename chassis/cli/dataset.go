package cli

// Dataset collection for `txco apply`: the DATASETS/ subtree pairs a SQLite
// artifact ("DATASETS/<name>.sqlite") with a named-query manifest
// ("DATASETS/<name>.yaml"). Manifests are small and ride the normal JSON
// draft body; artifacts can run to gigabytes, so they are hashed here by
// STREAMING (never read into memory) and enter the draft as fingerprint-only
// rows (Encoding "cas") after ensureDatasetBlobs streams any missing bytes to
// the chassis blob endpoint. The same streaming discipline serves BLOBS/
// seed files (blobs.go) through ensureBlobsResident.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
	"github.com/loremlabs/thanks-computer/chassis/dataset"
)

// casUpload is a local file whose bytes must be present in the chassis CAS
// before the draft referencing it (as a fingerprint-only row) can activate:
// a DATASETS/ artifact, a BLOBS/ seed file or a binary FILES/ asset.
type casUpload struct {
	Path      string // stack-relative, e.g. "DATASETS/books.sqlite", "BLOBS/faqs/a.md"
	LocalPath string // absolute path on disk
	Data      []byte // the bytes themselves, when already in memory (then no LocalPath)
	Hash      string // sha256 hex over the raw bytes (streamed)
	Size      int64
}

// open returns the upload's bytes from the start; each attempt opens afresh.
func (u casUpload) open() (io.ReadCloser, error) {
	if u.LocalPath == "" {
		return io.NopCloser(bytes.NewReader(u.Data)), nil
	}
	return os.Open(u.LocalPath)
}

// collectDatasetFiles walks <stackDir>/DATASETS/ and returns the draft rows
// (.yaml manifests inline; .sqlite artifacts fingerprint-only) plus the
// upload set for ensureDatasetBlobs. An absent DATASETS/ yields nil, nil, nil.
// Pairing (<name>.sqlite ↔ <name>.yaml) and query preparation are enforced by
// the chassis at activation; here we only fail fast on files that the server
// would reject at the write boundary (nesting, foreign extensions).
func collectDatasetFiles(stackDir string) ([]client.StackFile, []casUpload, error) {
	dir := filepath.Join(stackDir, dataset.Dir)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, nil, nil // no datasets → nothing to collect
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var files []client.StackFile
	var uploads []casUpload
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			return nil, nil, fmt.Errorf("%s/%s: nested directories are not allowed under %s/ (members are single <name>%s + <name>%s files)",
				dataset.Dir, name, dataset.Dir, dataset.ArtifactExt, dataset.ManifestExt)
		}
		rel := dataset.Dir + "/" + name
		switch {
		case dataset.IsArtifactPath(rel):
			p := filepath.Join(dir, name)
			hash, size, herr := hashFileStreaming(p)
			if herr != nil {
				return nil, nil, fmt.Errorf("hash %s: %w", rel, herr)
			}
			files = append(files, client.StackFile{
				Path:        rel,
				ContentHash: hash,
				Encoding:    "cas",
			})
			uploads = append(uploads, casUpload{Path: rel, LocalPath: p, Hash: hash, Size: size})
		case dataset.IsManifestPath(rel):
			content, rerr := os.ReadFile(filepath.Join(dir, name))
			if rerr != nil {
				return nil, nil, rerr
			}
			ch := sha256.Sum256(content)
			files = append(files, client.StackFile{
				Path:        rel,
				Content:     string(content),
				ContentHash: hex.EncodeToString(ch[:]),
			})
		default:
			return nil, nil, fmt.Errorf("%s: only <name>%s and <name>%s belong under %s/",
				rel, dataset.ArtifactExt, dataset.ManifestExt, dataset.Dir)
		}
	}
	return files, uploads, nil
}

// downloadBlobToFile streams a CAS blob to dest via temp+rename, verifying
// the sha256 on the way down — a corrupt or truncated transfer never
// replaces the destination. The pull path uses it for dataset artifacts and
// BLOBS/ seed files, whose bytes ride the blob plane rather than the JSON
// version detail.
func downloadBlobToFile(ctx context.Context, c *client.Client, hash, dest string) error {
	rc, _, err := c.GetBlob(ctx, hash)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".txco-blob-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), rc); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		return fmt.Errorf("blob %s: downloaded bytes hash to %s", hash, got)
	}
	return os.Rename(tmpName, dest)
}

// hashFileStreaming returns the sha256 hex + size of a file without loading
// it into memory — dataset artifacts are routinely far larger than RAM allows.
func hashFileStreaming(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ensureDatasetBlobs makes every collected artifact resident in the chassis
// CAS before the draft that references it is uploaded. Only new/changed
// artifacts are uploaded, so the (potentially slow) full integrity scan runs
// once per artifact version, client-side where the file was just built —
// corruption is caught before the bytes ship, not at activation.
func ensureDatasetBlobs(ctx context.Context, c *client.Client, uploads []casUpload, progress, stderr io.Writer) error {
	return ensureBlobsResident(ctx, c, uploads, func(u casUpload) error {
		return spin(progress, fmt.Sprintf("checking %s", u.Path), func() error {
			return dataset.IntegrityCheck(u.LocalPath)
		})
	}, progress, stderr)
}

// ensureBlobsResident makes every upload's bytes resident in the chassis CAS
// before the draft that references them is sent: one batch probe for which
// hashes are missing (a HEAD per hash on an older chassis), then an optional
// precheck and streamed PUTs (putBlobs) for the misses. Mirrors uploadComputes —
// activation verifies presence and refuses the version when a blob is
// missing, so failing here aborts the stack's deploy rather than leaving a
// doomed draft. Shared by DATASETS/ artifacts, BLOBS/ seed files and
// COMPUTES/ sources.
func ensureBlobsResident(ctx context.Context, c *client.Client, uploads []casUpload, precheck func(casUpload) error, progress, stderr io.Writer) error {
	if len(uploads) == 0 {
		return nil
	}
	missing, err := missingUploads(ctx, c, uploads)
	if err != nil {
		return err
	}
	if precheck != nil {
		checked := map[string]bool{}
		for _, u := range missing {
			if checked[u.Hash] {
				continue
			}
			checked[u.Hash] = true
			if err := precheck(u); err != nil {
				return fmt.Errorf("%s: %w", u.Path, err)
			}
		}
	}
	return putBlobs(ctx, c, missing, progress, stderr)
}

// missingUploads returns the uploads whose bytes the chassis CAS lacks.
func missingUploads(ctx context.Context, c *client.Client, uploads []casUpload) ([]casUpload, error) {
	hashes := make([]string, 0, len(uploads))
	for _, u := range uploads {
		hashes = append(hashes, u.Hash)
	}
	miss, err := c.MissingBlobs(ctx, hashes)
	if err == nil {
		want := make(map[string]bool, len(miss))
		for _, h := range miss {
			want[h] = true
		}
		var out []casUpload
		for _, u := range uploads {
			if want[u.Hash] {
				out = append(out, u)
			}
		}
		return out, nil
	}
	if !errors.Is(err, client.ErrNoMissingBlobs) {
		return nil, fmt.Errorf("blob probe: %w", err)
	}
	var out []casUpload
	for _, u := range uploads {
		ok, herr := c.HasBlob(ctx, u.Hash)
		if herr != nil {
			return nil, fmt.Errorf("%s: blob probe: %w", u.Path, herr)
		}
		if !ok {
			out = append(out, u)
		}
	}
	return out, nil
}
