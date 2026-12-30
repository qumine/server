package fetch

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotCached is a file to download from its own site: the cache doesn't
	// have it, or can't deliver it now.
	ErrNotCached = errors.New("not from the cache")
	// ErrBlocked is a file that the cache's administrator blocked. Don't
	// download it from its site either.
	ErrBlocked = errors.New("the download cache's administrator blocked this file")
)

const (
	// A cache is only a shortcut, so it may cost little time. These bound one
	// file: the connection, the wait for an answer, a pause, and all of it.
	cacheConnect = 2 * time.Second
	cacheAnswer  = 20 * time.Second
	cacheStall   = 15 * time.Second
	cacheFile    = 2 * time.Minute
	// cacheLost is how much time all files together may lose to it. After that,
	// or cacheFaults failures in a row, it isn't asked any more.
	cacheLost   = 2 * time.Minute
	cacheFaults = 2
	// A file that comes at least this fast, after cacheConnect, loses nothing.
	cacheSpeed = 4 << 20 // bytes per second

	// ExpectedDigest is the header that names a file's checksum to a cache.
	ExpectedDigest = "X-Expected-Digest"
)

// A Cache has public files that are asked for once before their own site. Its
// user goes on without it whatever happens to it. One is for one preparation of
// a server. The nil Cache has nothing.
type Cache struct {
	base   *url.URL
	client *http.Client

	mu     sync.Mutex
	faults int // in a row
	lost   time.Duration
}

// NewCache returns the cache at an HTTP(S) address, or nil if base isn't one
// without credentials, query and fragment.
func NewCache(base string) *Cache {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil
	}
	return &Cache{base: u, client: &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: cacheConnect}).DialContext,
			TLSHandshakeTimeout:   cacheConnect,
			ResponseHeaderTimeout: cacheAnswer,
			DisableCompression:    true,
			MaxIdleConnsPerHost:   parallel,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// A CachedFile is what to ask a Cache for. Hash checks it: Digest is
// "<algorithm>:<lowercase hex>" of it.
type CachedFile struct {
	URL, Digest string
	Hash        hash.Hash
	MaxBytes    int64
}

// Get writes the file into w and returns its size and whether the cache had it
// already. It fails with ErrNotCached, also when the bytes don't match, or with
// ErrBlocked. What it wrote until then is worthless.
func (c *Cache) Get(ctx context.Context, f CachedFile, w io.Writer) (n int64, hit bool, err error) {
	target := c.target(f.URL)
	if target == nil {
		return 0, false, ErrNotCached
	}
	left := c.left()
	if left <= 0 {
		return 0, false, ErrNotCached
	}
	start := time.Now()
	limited, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	n, hit, fault, err := c.get(limited, target, f, w)
	if ctx.Err() != nil {
		return n, false, ctx.Err()
	}
	c.note(fault, time.Since(start), n, err == nil)
	return n, hit, err
}

// target is where the cache has the file at raw, or nil for an address that is
// none of its business. Only public addresses without anything private in them
// may reach another program.
func (c *Cache) target(raw string) *url.URL {
	if c == nil {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" || !publicName(u.Hostname()) || len(u.Path) < 2 {
		return nil
	}
	t := *c.base
	t.RawPath = strings.TrimRight(t.EscapedPath(), "/") + "/" + u.Host + u.EscapedPath()
	t.Path = strings.TrimRight(t.Path, "/") + "/" + u.Host + u.Path
	return &t
}

func publicName(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if _, err := netip.ParseAddr(host); err == nil || !strings.Contains(host, ".") {
		return false
	}
	for _, private := range []string{".svc", ".local", ".localhost", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix(host, private) {
			return false
		}
	}
	return true
}

// left is how much time the next file may take, or nothing once the cache
// isn't to be asked any more.
func (c *Cache) left() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.faults >= cacheFaults {
		return 0
	}
	return min(cacheFile, cacheLost-c.lost)
}

func (c *Cache) note(fault bool, took time.Duration, n int64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fault {
		c.faults++
	} else {
		c.faults = 0
	}
	if ok {
		took -= cacheConnect + time.Duration(n)*time.Second/cacheSpeed
	}
	c.lost += max(took, 0)
}

// get makes the one attempt. fault is whether something is wrong with the cache,
// rather than that it doesn't have the file.
func (c *Cache) get(ctx context.Context, target *url.URL, f CachedFile, w io.Writer) (n int64, hit, fault bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return 0, false, true, ErrNotCached
	}
	req.Header.Set(ExpectedDigest, f.Digest)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, false, true, fmt.Errorf("%w: %w", ErrNotCached, StripURL(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusGone:
		return 0, false, false, ErrBlocked
	default:
		// It doesn't have the site, is busy, or the site didn't deliver. Only an
		// answer that no working cache gives is a fault.
		fault = resp.Header.Get("X-Cache-Reason") == "" && resp.StatusCode != http.StatusNotFound
		return 0, false, fault, fmt.Errorf("%w: %w", ErrNotCached, &HTTPError{Status: resp.StatusCode})
	}
	stall := time.AfterFunc(cacheStall, cancel)
	defer stall.Stop()
	body := &watchdogReader{r: io.LimitReader(resp.Body, f.MaxBytes+1), timer: stall, every: cacheStall}
	n, err = io.Copy(io.MultiWriter(w, f.Hash), body)
	if err != nil {
		return n, false, true, fmt.Errorf("%w: %w", ErrNotCached, StripURL(err))
	}
	if _, sum, _ := strings.Cut(f.Digest, ":"); n > f.MaxBytes || hex.EncodeToString(f.Hash.Sum(nil)) != sum {
		return n, false, true, fmt.Errorf("%w: it delivered other bytes than expected", ErrNotCached)
	}
	return n, strings.EqualFold(resp.Header.Get("X-Cache"), "HIT"), false, nil
}
