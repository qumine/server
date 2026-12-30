package fetch

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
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
	// ErrNotAsked is an ErrNotCached of a file the cache wasn't asked for.
	ErrNotAsked = fmt.Errorf("%w: it wasn't asked", ErrNotCached)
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
	// cacheLost is how much time all files together may lose to it: each wait for
	// an answer, all of a failure, and what a file takes longer than at
	// cacheSpeed. After that, or cacheFaults failures in a row, it isn't asked
	// any more.
	cacheLost   = 2 * time.Minute
	cacheFaults = 2
	cacheSpeed  = 4 << 20 // bytes per second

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

// A CachedFile is what to ask a Cache for: a file that its distributor offers
// to everybody. Digest is "sha1:", "sha256:" or "sha512:" and its lowercase hex.
type CachedFile struct {
	URL, Digest string
	MaxBytes    int64
}

var cacheDigests = map[string]func() hash.Hash{"sha1": sha1.New, "sha256": sha256.New, "sha512": sha512.New}

// Get writes the file into w and returns its size and what the cache says about
// it: "hit" if it had the file already, "miss" if not, or "". It fails with
// ErrNotCached, also when the bytes don't match, or with ErrBlocked. What it
// wrote until then is worthless.
//
// Only ask for files of public distributors. Get leaves out addresses that
// can't be one, but it can't know every private name, or a secret in a path.
func (c *Cache) Get(ctx context.Context, f CachedFile, w io.Writer) (n int64, result string, err error) {
	target := c.target(f.URL)
	algorithm, sum, _ := strings.Cut(f.Digest, ":")
	hashOf := cacheDigests[algorithm]
	if target == nil || hashOf == nil {
		return 0, "", ErrNotAsked
	}
	left := c.left()
	if left <= 0 {
		return 0, "", ErrNotAsked
	}
	limited, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	a := attempt{start: time.Now(), hash: hashOf(), sum: sum}
	err = c.get(limited, target, f, w, &a)
	if ctx.Err() != nil {
		return a.n, "", ctx.Err()
	}
	c.note(a, err == nil)
	return a.n, a.result, err
}

// An attempt is what get found out about the one try.
type attempt struct {
	start, answered time.Time
	hash            hash.Hash
	sum             string
	n               int64
	result          string
	// fault is whether something is wrong with the cache, rather than that it
	// doesn't have the file.
	fault bool
}

// target is where the cache has the file at raw, or nil for an address that
// can't be a public distributor's.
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

func (c *Cache) note(a attempt, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a.fault {
		c.faults++
	} else {
		c.faults = 0
	}
	lost := time.Since(a.start)
	if ok {
		transfer := time.Since(a.answered)
		lost += max(0, transfer-time.Duration(a.n)*time.Second/cacheSpeed) - transfer
	}
	c.lost += lost
}

func (c *Cache) get(ctx context.Context, target *url.URL, f CachedFile, w io.Writer, a *attempt) error {
	a.fault = true
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return ErrNotCached
	}
	req.Header.Set(ExpectedDigest, f.Digest)
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotCached, StripURL(err))
	}
	defer resp.Body.Close()
	a.answered = time.Now()
	if resp.StatusCode != http.StatusOK {
		// A cache says why it has no file: it doesn't know the site, is busy, or
		// the site didn't deliver. That is no fault of its own. Whatever else
		// answers here isn't a working cache, and can't forbid a download.
		reason := resp.Header.Get("X-Cache-Reason")
		a.fault = reason == "" && resp.StatusCode != http.StatusNotFound
		if resp.StatusCode == http.StatusGone && reason == "blocked" {
			return ErrBlocked
		}
		return fmt.Errorf("%w: %w", ErrNotCached, &HTTPError{Status: resp.StatusCode})
	}
	stall := time.AfterFunc(cacheStall, cancel)
	defer stall.Stop()
	body := &watchdogReader{r: io.LimitReader(resp.Body, f.MaxBytes+1), timer: stall, every: cacheStall}
	a.n, err = io.Copy(io.MultiWriter(w, a.hash), body)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotCached, StripURL(err))
	}
	if a.n > f.MaxBytes || hex.EncodeToString(a.hash.Sum(nil)) != a.sum {
		return fmt.Errorf("%w: it delivered other bytes than expected", ErrNotCached)
	}
	a.fault = false
	switch strings.ToUpper(resp.Header.Get("X-Cache")) {
	case "HIT":
		a.result = "hit"
	case "MISS":
		a.result = "miss"
	}
	return nil
}
