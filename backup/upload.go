// Package backup archives the data directory into pre-signed multipart
// uploads and restores archives into an empty data directory.
package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/fetch"
)

var errTooLarge = errors.New("archive exceeds the upload's size limit")

func validateUpload(up agentv1.Upload, approved string) error {
	if len(up.PartURLs) == 0 {
		return errors.New("upload.partURLs is empty")
	}
	if len(up.PartURLs) > 10000 {
		return errors.New("upload.partURLs has more than 10000 parts")
	}
	if up.PartSize < agentv1.MinPartSize || up.PartSize > agentv1.MaxPartSize {
		return fmt.Errorf("upload.partSize must be between %d and %d bytes", int64(agentv1.MinPartSize), int64(agentv1.MaxPartSize))
	}
	if up.MaxBytes <= 0 {
		return errors.New("upload.maxBytes must be positive")
	}
	var origin string
	for i, raw := range up.PartURLs {
		dest, err := uploadDestination(raw, approved)
		if err != nil {
			return fmt.Errorf("upload.partURLs[%d]: %w", i, err)
		}
		if i == 0 {
			origin = dest.Host
		} else if dest.Host != origin {
			return errors.New("all upload parts must use one origin")
		}
	}
	return nil
}

// uploader writes the parts of a pre-signed multipart upload, which the
// operator completes, and fails rather than exceed MaxBytes or the part
// URLs. Each part is buffered: a pre-signed PUT needs its length and a
// retry its bytes. Parts over maxMemoryPart spool to the data volume,
// because the agent shares the JVM's memory limit. It keeps ctx to
// implement io.Writer.
type uploader struct {
	ctx       context.Context
	client    *http.Client
	userAgent string
	origin    string
	up        agentv1.Upload
	limit     int64
	part      partBuffer
	parts     int
	total     int64 // bytes accepted by Write
	uploaded  int64 // bytes of the parts stored so far
	sha       hash.Hash
	progress  func(uploaded int64, parts int)
}

// maxMemoryPart is the largest part buffered in memory.
const maxMemoryPart = 16 << 20

// newUploader calls progress, if set, after every part. Large parts spool
// to spoolDir. client never follows redirects: a 302 would turn
// the PUT into a GET whose 200 stores nothing, so a 3xx fails the attempt.
func newUploader(ctx context.Context, client *http.Client, origin string, up agentv1.Upload, spoolDir string, progress func(int64, int)) (*uploader, error) {
	limit := min(up.MaxBytes, int64(len(up.PartURLs))*up.PartSize)
	if client == nil {
		client = fetch.HTTPClient()
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u := &uploader{origin: origin, ctx: ctx, client: &noRedirects, up: up, limit: limit, sha: sha256.New(), progress: progress}
	if up.PartSize <= 0 || up.PartSize > agentv1.MaxPartSize {
		return nil, errors.New("invalid upload part size")
	}
	if up.PartSize > maxMemoryPart {
		fb, err := newFileBuffer(spoolDir)
		if err != nil {
			return nil, err
		}
		u.part = fb
	} else {
		u.part = &memBuffer{buf: make([]byte, 0, up.PartSize)}
	}
	return u, nil
}

func (u *uploader) Write(p []byte) (int, error) {
	if u.total+int64(len(p)) > u.limit {
		return 0, fmt.Errorf("%w (%d bytes, %d parts of %d bytes)", errTooLarge, u.up.MaxBytes, len(u.up.PartURLs), u.up.PartSize)
	}
	n := len(p)
	u.sha.Write(p)
	u.total += int64(n)
	for len(p) > 0 {
		room := u.up.PartSize - u.part.Len()
		take := int(min(room, int64(len(p))))
		if err := u.part.Append(p[:take]); err != nil {
			return 0, err
		}
		p = p[take:]
		if u.part.Len() == u.up.PartSize {
			if err := u.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

// Close uploads the last part and releases the buffer.
func (u *uploader) Close() error {
	defer u.part.Release()
	if u.part.Len() > 0 || u.parts == 0 {
		return u.flush()
	}
	return nil
}

// Abort releases the buffer without uploading.
func (u *uploader) Abort() {
	u.part.Release()
}

func (u *uploader) flush() error {
	if u.parts >= len(u.up.PartURLs) {
		return fmt.Errorf("%w: no part URL left", errTooLarge)
	}
	partURL := u.up.PartURLs[u.parts]
	number := u.parts + 1
	size := u.part.Len()
	err := fetch.Retry(u.ctx, 4, func() error { return u.put(partURL, u.part.Reader(), size) })
	if err != nil {
		return fmt.Errorf("uploading part %d: %w", number, err)
	}
	u.parts++
	u.uploaded += size
	if err := u.part.Reset(); err != nil {
		return err
	}
	if u.progress != nil {
		u.progress(u.uploaded, u.parts)
	}
	return nil
}

// partTimeout bounds one PUT, body and response, so a stalled store fails
// the attempt: 2 minutes plus 4 seconds per MiB (256 KiB/s).
func partTimeout(size int64) time.Duration {
	return 2*time.Minute + time.Duration(size>>20)*4*time.Second
}

func (u *uploader) put(partURL string, body io.Reader, size int64) error {
	ctx, cancel := context.WithTimeout(u.ctx, partTimeout(size))
	defer cancel()
	dest, err := uploadDestination(partURL, u.origin)
	if err != nil {
		return err
	}
	if u.origin == "" {
		return errors.New("part URL does not match the approved backup origin")
	}
	// Only copy the signed object path and query. Never resolve a network
	// reference or rebuild the authority from the request.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.origin, body)
	if err != nil {
		return errors.New("invalid backup origin")
	}
	req.URL.Path, req.URL.RawPath = dest.Path, dest.RawPath
	req.URL.RawQuery, req.URL.ForceQuery = dest.RawQuery, dest.ForceQuery
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("User-Agent", u.userAgent)
	resp, err := u.client.Do(req)
	if err != nil {
		return fetch.StripURL(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &fetch.HTTPError{Status: resp.StatusCode}
	}
	return nil
}

type partBuffer interface {
	Append(p []byte) error
	Len() int64
	// Reader returns a fresh reader over the part (one per attempt).
	Reader() io.Reader
	Reset() error
	Release()
}

type memBuffer struct{ buf []byte }

func (m *memBuffer) Append(p []byte) error { m.buf = append(m.buf, p...); return nil }
func (m *memBuffer) Len() int64            { return int64(len(m.buf)) }
func (m *memBuffer) Reader() io.Reader     { return bytes.NewReader(m.buf) }
func (m *memBuffer) Reset() error          { m.buf = m.buf[:0]; return nil }
func (m *memBuffer) Release()              { m.buf = nil }

type fileBuffer struct {
	f    *os.File
	size int64
}

func newFileBuffer(dir string) (*fileBuffer, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	removeLeakedParts(dir)
	f, err := os.CreateTemp(dir, "backup-part-*")
	if err != nil {
		return nil, err
	}
	// Only the descriptor is used, so the space is freed even after a kill.
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return &fileBuffer{f: f}, nil
}

func (b *fileBuffer) Append(p []byte) error {
	n, err := b.f.WriteAt(p, b.size)
	b.size += int64(n)
	return err
}
func (b *fileBuffer) Len() int64        { return b.size }
func (b *fileBuffer) Reader() io.Reader { return io.NewSectionReader(b.f, 0, b.size) }
func (b *fileBuffer) Reset() error      { b.size = 0; return b.f.Truncate(0) }
func (b *fileBuffer) Release()          { b.f.Close() }

// removeLeakedParts removes what releases up to v0.5.0 left behind when they
// were killed. A backup writes or uploads each part within hours, so a file
// untouched for a day is not one of a backup that still runs.
func removeLeakedParts(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "backup-part-") {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
