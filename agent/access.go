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
	"path/filepath"
	"time"

	runtimev1 "github.com/qumine/server/api/runtime/v1"

	"github.com/qumine/server/access"
	"github.com/qumine/server/config"
	"github.com/qumine/server/datadir"
	"github.com/qumine/server/dist"
)

// maxAccessBackoff bounds the wait before retrying a failed access change.
const maxAccessBackoff = 5 * time.Minute

// identity derives the server's ID from the agent token, which Operator binds
// to the MinecraftServer's UID. The world can be shared, so the ID must not
// reveal the token.
func identity(tokenFile, host string) access.Identity {
	id := access.Identity{Host: host}
	token, err := os.ReadFile(tokenFile)
	token = bytes.TrimSpace(token)
	if err != nil || len(token) == 0 {
		return id
	}
	mac := hmac.New(sha256.New, token)
	mac.Write([]byte("qumine server ID"))
	id.Server = hex.EncodeToString(mac.Sum(nil)[:16])
	return id
}

// noteHost settles, on a volume from before v0.9.1, whether a server ran on it
// or an older restore Job filled it. It runs before this start installs
// anything, and is kept in case the start is interrupted.
func noteHost(d *datadir.Dir, host string) error {
	if datadir.Exists(filepath.Join(d.Path, datadir.Host)) {
		return nil
	}
	if !dist.Installed(d) {
		host = ""
	}
	return d.WriteFile(datadir.Host, []byte(host), 0o644)
}

// watchAccess polls the access file, since kubelet replaces it through a
// symlink swap, and applies the latest valid content until apply fully
// succeeds. A failed apply can leave part of a change in place, so even a
// return to the previously applied bytes is applied again. Retries back
// off, so a rate-limited player lookup is not hammered; a change is
// applied at the next poll. want, the content to apply, is nil while
// applied is fully applied. A named file must exist, so one that is gone
// changes nothing (config.Paths.AccessNamed).
func watchAccess(ctx context.Context, path string, named bool, applied []byte, want *runtimev1.Access, interval time.Duration, log *slog.Logger, apply func(*runtimev1.Access) error) {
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
		if errors.Is(err, fs.ErrNotExist) && !named {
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
