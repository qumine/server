package agent

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	agentv1 "github.com/qumine/server/api/agent/v1"
	"github.com/qumine/server/datadir"
)

func metric(name, help string) *prometheus.Desc {
	return prometheus.NewDesc("qumine_server_"+name, help, nil, nil)
}

var (
	lastPing       = metric("last_successful_ping_timestamp_seconds", "Unix time of the last successful game status ping.")
	pingFailures   = metric("consecutive_ping_failures", "Consecutive failed game status pings.")
	ready          = metric("ready", "Whether the game is accepting players.")
	started        = metric("start_time_seconds", "Unix start time of the game process.")
	startup        = metric("startup_duration_seconds", "Time from game launch to first readiness.")
	players        = metric("players_online", "Players reported by the game.")
	capacity       = metric("players_max", "Player capacity reported by the game.")
	tps            = metric("tps", "Completed game ticks per second.")
	mspt           = metric("mspt", "Mean milliseconds spent processing one tick.")
	cpu            = metric("cpu_seconds_total", "Container CPU time in seconds.")
	cpuLimit       = metric("cpu_limit_cores", "Configured container CPU limit in cores.")
	memory         = metric("memory_bytes", "Container memory working set.")
	memoryLimit    = metric("memory_limit_bytes", "Configured container memory limit.")
	heap           = metric("heap_bytes", "Java heap in use after the last collection.")
	heapLimit      = metric("heap_limit_bytes", "Maximum Java heap size.")
	disk           = metric("data_bytes", "Allocated bytes in the data directory at the last completed scan.")
	availableSpace = metric("data_available_bytes", "Bytes available to the agent on the data filesystem.")
	totalSpace     = metric("data_capacity_bytes", "Total capacity of the data filesystem in bytes.")
	downloads      = metric("downloads_total", "Verified runtime downloads during this boot.")
	downloadBytes  = metric("download_bytes_total", "Verified runtime bytes downloaded during this boot.")
)

// serverMetrics uses the same freshness and readiness rules as the agent API.
// Missing measurements (e.g. MSPT on Bedrock) must not look like zero.
type serverMetrics struct{ state *state }

func (m serverMetrics) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		ready, lastPing, pingFailures, started, startup, players, capacity, tps, mspt,
		cpu, cpuLimit, memory, memoryLimit, heap, heapLimit,
		disk, availableSpace, totalSpace, downloads, downloadBytes,
	} {
		ch <- desc
	}
}

func (m serverMetrics) Collect(ch chan<- prometheus.Metric) {
	m.state.mu.Lock()
	st, _ := m.state.snapshotLocked()
	last, failures := m.state.lastPing, m.state.failures
	m.state.mu.Unlock()
	gauge := func(d *prometheus.Desc, v float64) { ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v) }
	counter := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v)
	}
	if !last.IsZero() {
		gauge(lastPing, float64(last.Unix()))
	}
	gauge(pingFailures, float64(failures))
	if st.State == agentv1.StateRunning {
		gauge(ready, 1)
		gauge(players, float64(st.Players.Online))
		gauge(capacity, float64(st.Players.Max))
	} else {
		gauge(ready, 0)
	}
	if !st.StartedAt.IsZero() {
		gauge(started, float64(st.StartedAt.Unix()))
	}
	if i := st.Installation; i != nil {
		if i.Phase == "Ready" {
			gauge(startup, float64(i.StartupMillis)/1000)
		}
		counter(downloads, float64(i.Downloads))
		counter(downloadBytes, float64(i.DownloadBytes))
	}
	if t := st.Ticks; t != nil {
		gauge(tps, t.TPS)
		if t.MSPT != nil {
			gauge(mspt, *t.MSPT)
		}
	}
	if r := st.Resources; r != nil {
		counter(cpu, float64(r.CPUUsageMicros)/1e6)
		if r.CPULimitMillis > 0 {
			gauge(cpuLimit, float64(r.CPULimitMillis)/1000)
		}
		gauge(memory, float64(r.MemoryBytes))
		if r.MemoryLimitBytes > 0 {
			gauge(memoryLimit, float64(r.MemoryLimitBytes))
		}
		if h := r.Heap; h != nil {
			gauge(heap, float64(h.UsedBytes))
			if h.MaxBytes > 0 {
				gauge(heapLimit, float64(h.MaxBytes))
			}
		}
	}
	if available, total, ok := datadir.Space(m.state.dataDir); ok {
		gauge(availableSpace, float64(available))
		gauge(totalSpace, float64(total))
	}
	if n, ok := m.state.usage.sample(m.state.dataDir, false); ok {
		gauge(disk, float64(n))
	}
}

type backupMetrics struct {
	count    *prometheus.CounterVec
	duration prometheus.Histogram
	pause    prometheus.Histogram
}

func newBackupMetrics() backupMetrics {
	buckets := []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600}
	m := backupMetrics{
		count:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "qumine_server_backups_total", Help: "Completed live backups by outcome."}, []string{"result"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "qumine_server_backup_duration_seconds", Help: "Time to finish live backups including failed attempts.", Buckets: buckets}),
		pause:    prometheus.NewHistogram(prometheus.HistogramOpts{Name: "qumine_server_backup_save_pause_seconds", Help: "Time from attempting save-off through save-on cleanup for live backups that owe save-on.", Buckets: buckets}),
	}
	// Start at zero so rate() can see the first completion.
	m.count.WithLabelValues("success")
	m.count.WithLabelValues("error")
	return m
}

func (m backupMetrics) observe(elapsed time.Duration, err error) {
	result := "success"
	if err != nil {
		result = "error"
	}
	m.count.WithLabelValues(result).Inc()
	m.duration.Observe(elapsed.Seconds())
}
