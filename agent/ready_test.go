package agent

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qumine/server/ping"
)

// That the server was ready is saved before anybody hears of it, and again
// until that works. It is no reason to keep players out.
func TestReadyIsSavedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		st := &state{}
		saves := 0
		st.onReady = func() error {
			st.mu.Lock()
			defer st.mu.Unlock()
			if saves++; saves == 1 && st.ready {
				t.Error("ready before it was saved")
			}
			if saves < 3 {
				return errors.New("no space")
			}
			return nil
		}
		pings := func(context.Context, string, bool) (*ping.Status, error) { return &ping.Status{}, nil }
		go monitor(ctx, st, pings, "", false, time.Second, time.Second, 0, make(chan time.Time), slog.New(slog.DiscardHandler))
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		st.mu.Lock()
		if !st.ready || saves != 1 {
			t.Errorf("after one ping: ready %v, %d saves", st.ready, saves)
		}
		st.mu.Unlock()
		time.Sleep(5 * time.Second)
		cancel()
		synctest.Wait()
		if saves != 3 {
			t.Errorf("%d saves, want 3", saves)
		}
	})
}
