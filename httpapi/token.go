package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// TokenSource holds the agent token, re-read from its file at most every
// five seconds, since the operator rotates the mounted Secret.
type TokenSource struct {
	Path string

	mu      sync.Mutex
	digest  [sha256.Size]byte
	valid   bool
	checked time.Time
}

func NewTokenSource(path string) *TokenSource {
	t := &TokenSource{Path: path}
	t.refresh(true)
	return t
}

func (t *TokenSource) refresh(force bool) {
	if !force && time.Since(t.checked) < 5*time.Second {
		return
	}
	t.checked = time.Now()
	data, err := os.ReadFile(t.Path)
	tok := strings.TrimSpace(string(data))
	if err != nil || tok == "" {
		t.valid = false // an empty token never authenticates
		return
	}
	t.digest, t.valid = sha256.Sum256([]byte(tok)), true
}

// Valid checks the request's bearer token in constant time.
func (t *TokenSource) Valid(r *http.Request) bool {
	if t == nil {
		return false
	}
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	tok = strings.TrimSpace(tok)
	t.mu.Lock()
	t.refresh(false)
	digest, valid := t.digest, t.valid
	t.mu.Unlock()
	got := sha256.Sum256([]byte(tok))
	// Digests keep the comparison constant-time whatever the length.
	return subtle.ConstantTimeCompare(got[:], digest[:]) == 1 && valid && tok != ""
}
