package cli

// Binary FILES/ assets (images, fonts) deploy by reference. The draft PUT
// carries a stack's whole file set in one JSON body, where a binary costs a
// third more as base64 and is re-sent on every deploy, changed or not; a site
// with a few thousand images outgrew what a proxy in front of the chassis
// accepts (Cloudflare: 100 MB). So their bytes go up first, one request each
// and only when the chassis lacks them, and the draft names them by hash.
//
// Text stays inline. It costs little extra there, and a rebuilt site changes
// most of its pages at once: one request carries them far faster than
// thousands would.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

const (
	// blobUploadConcurrency bounds the blob PUTs in flight for one stack.
	blobUploadConcurrency = 8
	// blobUploadRetries is how often one blob PUT is retried after a
	// transient failure, so a blip doesn't fail a deploy of many files.
	blobUploadRetries = 3
)

// offloadBinaryAssets uploads the binary FILES/ rows' bytes the chassis lacks
// and turns those rows, IN PLACE, into fingerprint-only ones (Encoding
// "cas"). Callers holding the same slice see the change; content hashes, and
// so the manifest hash, stay as they were. A chassis without the batch probe
// or without a file store keeps the inline rows, which every chassis accepts.
func offloadBinaryAssets(ctx context.Context, c *client.Client, files []client.StackFile, progress, stderr io.Writer) error {
	var rows []int
	var hashes []string
	for i, f := range files {
		if f.Encoding == "base64" && strings.HasPrefix(f.Path, "FILES/") && f.ContentHash != "" {
			rows = append(rows, i)
			hashes = append(hashes, f.ContentHash)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	missing, err := c.MissingBlobs(ctx, hashes)
	if err != nil {
		var he *client.HTTPError
		if errors.Is(err, client.ErrNoMissingBlobs) || (errors.As(err, &he) && he.StatusCode == http.StatusServiceUnavailable && he.Code == "no_filecas") {
			return nil
		}
		return fmt.Errorf("blob probe: %w", err)
	}
	want := make(map[string]bool, len(missing))
	for _, h := range missing {
		want[h] = true
	}
	var uploads []casUpload
	for _, i := range rows {
		f := files[i]
		if !want[f.ContentHash] {
			continue
		}
		data, derr := base64.StdEncoding.DecodeString(f.Content)
		if derr != nil {
			return fmt.Errorf("%s: %w", f.Path, derr)
		}
		// The bytes that were hashed, not the file again: it may have changed.
		uploads = append(uploads, casUpload{Path: f.Path, Data: data, Hash: f.ContentHash, Size: int64(len(data))})
	}
	if err := putBlobs(ctx, c, uploads, progress, stderr); err != nil {
		return err
	}
	for _, i := range rows {
		files[i].Content, files[i].Encoding = "", "cas"
	}
	return nil
}

// putBlobs streams uploads to the chassis CAS, several at a time and each
// distinct hash once. A deploy it fails can simply be run again: what already
// arrived isn't sent twice.
func putBlobs(ctx context.Context, c *client.Client, uploads []casUpload, progress, stderr io.Writer) error {
	seen := make(map[string]bool, len(uploads))
	var todo []casUpload
	var size int64
	for _, u := range uploads {
		if seen[u.Hash] {
			continue
		}
		seen[u.Hash] = true
		todo = append(todo, u)
		size += u.Size
	}
	if len(todo) == 0 {
		return nil
	}
	label := fmt.Sprintf("uploading %s (%s bytes)", todo[0].Path, humanBytes(size))
	if len(todo) > 1 {
		label = fmt.Sprintf("uploading %d new files (%s bytes)", len(todo), humanBytes(size))
	}
	notes := &lockedWriter{w: stderr}
	return spin(progress, label, func() error {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(blobUploadConcurrency)
		for _, u := range todo {
			g.Go(func() error {
				err := retryStep(gctx, notes, u.Path, blobUploadRetries, nil, func() error {
					r, err := u.open()
					if err != nil {
						return err
					}
					defer r.Close()
					return c.PutBlob(gctx, u.Hash, r, u.Size)
				})
				if err != nil {
					return fmt.Errorf("%s: blob upload: %w", u.Path, err)
				}
				return nil
			})
		}
		return g.Wait()
	})
}

// lockedWriter lets concurrent uploads share one stderr.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
