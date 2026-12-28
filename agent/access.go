package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/config"
)

// maxAccessBackoff bounds the wait before retrying a failed access change.
const maxAccessBackoff = 5 * time.Minute

// serverID identifies this server in state that travels with the world. It
// derives from the agent token, which Operator binds to the MinecraftServer's
// UID, and is "" without one. The world can be shared, so it must not reveal
// the token.
func serverID(tokenFile string) string {
	data, err := os.ReadFile(tokenFile)
	token := bytes.TrimSpace(data)
	if err != nil || len(token) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, token)
	mac.Write([]byte("qumine server ID"))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// watchAccess polls the access file, since kubelet replaces it through a
// symlink swap, and applies the latest valid content until apply fully
// succeeds. A failed apply can leave part of a change in place, so even a
// return to the previously applied bytes is applied again. Retries back
// off, so a rate-limited player lookup is not hammered; a change is
// applied at the next poll. want, the content to apply, is nil while
// applied is fully applied.
func watchAccess(ctx context.Context, path string, applied []byte, want *runtimev1.Access, interval time.Duration, log *slog.Logger, apply func(*runtimev1.Access) error) {
	t := time.NewTicker(interval)
	defer t.Stop()
	latest, invalid := applied, []byte(nil)
	var backoff time.Duration
	var retryAt time.Time
	var readFailed bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			data, err = nil, nil
		}
		if err != nil && !readFailed {
			log.Warn("reading access file", "err", err)
		}
		readFailed = err != nil
		switch {
		case readFailed, bytes.Equal(data, latest), invalid != nil && bytes.Equal(data, invalid):
		default:
			a, err := config.ParseAccess(data)
			if err != nil {
				log.Error("ignoring invalid access file", "err", err)
				invalid = data
				break
			}
			log.Info("access file changed")
			latest, want, backoff, retryAt = data, a, 0, time.Time{}
		}
		if want == nil || time.Now().Before(retryAt) {
			continue
		}
		if err := apply(want); err != nil {
			backoff = min(max(2*backoff, interval), maxAccessBackoff)
			retryAt = time.Now().Add(backoff)
			t.Reset(interval) // polls restart here, so one lands on retryAt
			log.Error("applying access change, retrying", "err", err, "in", backoff)
			continue
		}
		want = nil
	}
}
