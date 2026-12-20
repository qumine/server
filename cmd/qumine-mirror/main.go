// Command qumine-mirror serves only the trusted runtime artifact index.
// Deploy a single writer on a private network with a dedicated volume.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/qumine/server/dist"
	"github.com/qumine/server/internal/monitoring"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:8090", "private HTTP listener")
	metrics := flag.String("metrics-bind-address", "0", "private Prometheus listener (0 disables)")
	dir := flag.String("cache", "/cache", "private cache directory")
	manifest := flag.String("manifest", "/opt/qumine/versions.json", "trusted runtime pins")
	flag.Parse()
	log, err := monitoring.Logger(os.Stderr, "qumine-mirror")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := serve(log, *addr, *metrics, *dir, *manifest); err != nil {
		log.Error("mirror stopped", "err", err)
		os.Exit(1)
	}
}

func serve(log *slog.Logger, addr, metrics, dir, manifest string) error {
	pins, err := dist.LoadReleases(manifest)
	if err != nil {
		return err
	}
	m, err := dist.NewMirror(dir, pins)
	if err != nil {
		return err
	}
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "qumine_mirror_cache_requests_total", Help: "Cache lookups for permitted artifacts by outcome."}, []string{"result"})
	for _, result := range []string{"hit", "miss", "error"} {
		requests.WithLabelValues(result)
	}
	sent := prometheus.NewCounter(prometheus.CounterOpts{Name: "qumine_mirror_response_bytes_total", Help: "Response body bytes written while serving verified artifacts."})
	failures := prometheus.NewCounter(prometheus.CounterOpts{Name: "qumine_mirror_upstream_failures_total", Help: "Failed upstream downloads including verification failures."})
	var failing atomic.Bool
	m.OnFetch = func(err error) {
		if err != nil {
			failures.Inc()
			if !failing.Swap(true) {
				log.Warn("mirror fetch failed", "err", err)
			}
		} else if failing.Swap(false) {
			log.Info("mirror fetch succeeded after failure")
		}
	}
	stop, err := monitoring.Listen(metrics, log, requests, sent, failures)
	if err != nil {
		return err
	}
	defer stop()
	if metrics != "0" && metrics != "" {
		m.OnServe = func(result string, n int64) {
			requests.WithLabelValues(result).Inc()
			sent.Add(float64(n))
		}
	}
	s := http.Server{
		Addr:              addr,
		Handler:           m,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       45 * time.Second,
		MaxHeaderBytes:    16384,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	log.Info("mirror listening", "selections", len(pins), "addr", addr)
	return s.ListenAndServe()
}
