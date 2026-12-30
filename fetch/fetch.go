// Package fetch downloads files over HTTPS with checksum verification and
// size limits.
package fetch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Checksum is a parsed "<algorithm>:<hex>" digest.
type Checksum struct {
	Algorithm string
	Sum       []byte
}

// ParseChecksum parses "sha256:<hex>" or "sha512:<hex>".
func ParseChecksum(s string) (Checksum, error) {
	algo, hexSum, ok := strings.Cut(s, ":")
	if !ok {
		return Checksum{}, fmt.Errorf("checksum %q is not <algorithm>:<hex>", s)
	}
	var size int
	switch algo {
	case "sha256":
		size = sha256.Size
	case "sha512":
		size = sha512.Size
	default:
		return Checksum{}, fmt.Errorf("checksum algorithm %q is not supported (sha256, sha512)", algo)
	}
	sum, err := hex.DecodeString(hexSum)
	if err != nil || len(sum) != size || strings.ToLower(hexSum) != hexSum {
		return Checksum{}, fmt.Errorf("checksum %q is not a lowercase %s digest", s, algo)
	}
	return Checksum{Algorithm: algo, Sum: sum}, nil
}

func (c Checksum) New() hash.Hash {
	if c.Algorithm == "sha512" {
		return sha512.New()
	}
	return sha256.New()
}

func (c Checksum) Matches(sum []byte) bool { return subtle.ConstantTimeCompare(c.Sum, sum) == 1 }

func (c Checksum) String() string { return c.Algorithm + ":" + hex.EncodeToString(c.Sum) }

// FileName is "<algorithm>-<hex>".
func (c Checksum) FileName() string { return c.Algorithm + "-" + hex.EncodeToString(c.Sum) }

// VerifyFile reports whether path is a readable, regular file with the
// checksum. The open does not block, so a FIFO is refused instead of
// waiting for a writer.
func (c Checksum) VerifyFile(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	h := c.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return c.Matches(h.Sum(nil))
}

var (
	ErrTooLarge = errors.New("exceeds the size limit")
	errStalled  = errors.New("no progress")
)

type MismatchError struct {
	Want, Got string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("checksum mismatch: want %s, got %s", e.Want, e.Got)
}

// HTTPError is a non-2xx response. The body is left out: a service or
// proxy can echo the signed request in it.
type HTTPError struct {
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// HTTPClient serves addon, pack and archive downloads, name lookups and
// uploads to a pinned origin. Game files use dist.Client's own client, which
// honors proxy variables. No overall timeout, since archives can be large.
var HTTPClient = sync.OnceValue(func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = parallel
	t.TLSHandshakeTimeout = 30 * time.Second
	t.ResponseHeaderTimeout = 2 * time.Minute
	t.Proxy = nil // the Pod's egress is the only route; ignore proxy variables
	return &http.Client{Transport: t, CheckRedirect: HTTPSRedirectsOnly}
})

// HTTPSRedirectsOnly keeps the original HTTPS guarantee on redirects.
// Explicit HTTP mirrors may still be used for digest-verified objects.
func HTTPSRedirectsOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.User != nil {
		return errors.New("redirect URL must not contain credentials")
	}
	if req.URL.Scheme != "https" && len(via) > 0 && via[len(via)-1].URL.Scheme == "https" {
		return fmt.Errorf("redirect to non-https URL %s refused", Redact(req.URL.String()))
	}
	return nil
}

// Downloader fetches URLs. The zero value uses HTTPClient.
type Downloader struct {
	Client    *http.Client
	UserAgent string
}

const stallTimeout = 2 * time.Minute

func (d *Downloader) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return HTTPClient()
}

func (d *Downloader) request(ctx context.Context, rawURL string, firstByte bool) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("invalid download URL")
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("URL %s is not https", Redact(rawURL))
	}
	if u.User != nil {
		return nil, errors.New("URL must not contain credentials")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, StripURL(err)
	}
	req.Header.Set("User-Agent", d.UserAgent)
	if firstByte {
		req.Header.Set("Range", "bytes=0-0")
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", Redact(rawURL), StripURL(err))
	}
	return resp, nil
}

// Available requests the first byte of a required file of about size bytes and
// maxBytes at most. Some CDNs don't support HEAD or ignore Range. Close the
// response without streaming the rest. The actual installation must still
// verify the full checksum.
func (d *Downloader) Available(ctx context.Context, rawURL string, size, maxBytes int64) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := d.request(ctx, rawURL, size > 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &HTTPError{Status: resp.StatusCode}
	}
	if resp.StatusCode == http.StatusOK && resp.ContentLength > maxBytes {
		return fmt.Errorf("file has %d bytes: it %w of %d bytes", resp.ContentLength, ErrTooLarge, maxBytes)
	}
	if size == 0 {
		return nil
	}
	var b [1]byte
	_, err = io.ReadFull(resp.Body, b[:])
	return StripURL(err)
}

// Fetch streams url into w, failing if the body is larger than maxBytes.
func (d *Downloader) Fetch(ctx context.Context, rawURL string, w io.Writer, maxBytes int64) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	resp, err := d.request(ctx, rawURL, false)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return 0, fmt.Errorf("downloading %s: %w", Redact(rawURL), &HTTPError{Status: resp.StatusCode})
	}
	if resp.ContentLength > maxBytes {
		return 0, fmt.Errorf("downloading %s: %d bytes %w of %d bytes", Redact(rawURL), resp.ContentLength, ErrTooLarge, maxBytes)
	}
	body := &watchdogReader{r: resp.Body, timer: time.AfterFunc(stallTimeout, func() {
		cancel(fmt.Errorf("%w for %s", errStalled, stallTimeout))
	})}
	defer body.timer.Stop()
	var src io.Reader = body
	if maxBytes < math.MaxInt64 {
		src = io.LimitReader(body, maxBytes+1)
	}
	n, err := io.Copy(w, src)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		return n, fmt.Errorf("downloading %s: %w", Redact(rawURL), StripURL(err))
	}
	if n > maxBytes {
		return n, fmt.Errorf("downloading %s: %w of %d bytes", Redact(rawURL), ErrTooLarge, maxBytes)
	}
	return n, nil
}

// FetchFile downloads url into a new temporary file in dir, verifying the
// checksum. On failure nothing is left behind.
func (d *Downloader) FetchFile(ctx context.Context, rawURL, dir string, sum Checksum, maxBytes int64) (string, int64, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", 0, err
	}
	n, err := d.FetchTo(ctx, rawURL, f, sum, maxBytes)
	if err != nil {
		os.Remove(f.Name())
		return "", n, err
	}
	return f.Name(), n, nil
}

// FetchTo downloads url into f, verifying the checksum, and closes f.
func (d *Downloader) FetchTo(ctx context.Context, rawURL string, f *os.File, sum Checksum, maxBytes int64) (int64, error) {
	h := sum.New()
	n, err := d.Fetch(ctx, rawURL, io.MultiWriter(f, h), maxBytes)
	if got := h.Sum(nil); err == nil && !sum.Matches(got) {
		err = &MismatchError{Want: sum.String(), Got: sum.Algorithm + ":" + hex.EncodeToString(got)}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// parallel is how many files an addon or modpack sync downloads at once.
const parallel = 4

// Each calls fn for every item, parallel at a time. A failure does not stop
// the other items: Each waits for all it started and returns the error of the
// first item in order that failed. An item ctx kept from starting has failed.
func Each[T any](ctx context.Context, items []T, fn func(T) error) error {
	errs := make([]error, len(items))
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, item := range items {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if errs[i] = ctx.Err(); errs[i] != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			errs[i] = fn(item)
		})
	}
	wg.Wait()
	return cmp.Or(errs...)
}

// Retry runs fn up to attempts times while it fails with a temporary error.
func Retry(ctx context.Context, attempts int, fn func() error) error {
	var err error
	delay := time.Second
	for i := range attempts {
		if err = fn(); err == nil || !Temporary(err) {
			return err
		}
		if i == attempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay *= 3
	}
	return err
}

// Temporary reports whether err is worth retrying: the network or the
// service failed, not this host's disk, a check of ours or the content.
func Temporary(err error) bool {
	if he, ok := errors.AsType[*HTTPError](err); ok {
		return he.Status >= 500 || he.Status == http.StatusTooManyRequests
	}
	if _, ok := errors.AsType[*MismatchError](err); ok || errors.Is(err, ErrTooLarge) || errors.Is(err, context.Canceled) {
		return false
	}
	// A full disk reports a syscall.Errno, which is a net.Error too.
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*os.LinkError](err); ok {
		return false
	}
	// These wrappers are a net.Error whatever they hold, such as an untrusted
	// certificate, a refused redirect or an address the dialer refused.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if oe, ok := errors.AsType[*net.OpError](err); ok && oe.Op == "dial" {
		err = oe.Err
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	if _, ok := errors.AsType[streamError](err); ok {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errStalled)
}

// streamError matches net/http's internal HTTP/2 stream error, whose As
// method converts it to any struct with these fields.
type streamError struct {
	StreamID uint32
	Code     uint32
	Cause    error
}

func (e streamError) Error() string { return fmt.Sprintf("HTTP/2 stream error %d", e.Code) }

type watchdogReader struct {
	r     io.Reader
	timer *time.Timer
	every time.Duration // stallTimeout if zero
}

func (w *watchdogReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if n > 0 {
		w.timer.Reset(cmp.Or(w.every, stallTimeout))
	}
	return n, err
}

// Redact removes the query string, where pre-signed URLs carry
// credentials, for logs and messages.
func Redact(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid URL>"
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

// StripURL removes the URL from a *url.Error, so pre-signed query strings
// never reach logs or messages.
func StripURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}
