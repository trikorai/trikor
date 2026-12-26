package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/metrics"
	"github.com/trikorai/trikor/internal/recommender"
)

// minInterval keeps a misconfigured serve from hammering Prometheus and the API server.
const minInterval = time.Minute

type serveFlags struct {
	scanFlags
	listen, clusterName string
	interval, timeout   time.Duration
}

func newServeCommand(info BuildInfo, deps Deps) *cobra.Command {
	fl := &serveFlags{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Rescan on an interval and expose results on /metrics (read-only; for Prometheus + Grafana)",
		Long: `serve runs the same read-only scan + recommend as the CLI every --interval and serves:
  /metrics  Prometheus text format (requests, recommendations, usage, idle cost, savings, skips)
  /healthz  200 while the process is up
  /readyz   200 once a scan has succeeded
It never writes to the cluster and never opens PRs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if fl.interval < minInterval {
				return fmt.Errorf("--interval must be at least %s, got %s", minInterval, fl.interval)
			}
			// Fail fast on a bad or unlisted context instead of logging errors forever.
			if err := checkServeContext(cmd, fl); err != nil {
				return err
			}
			path, err := cmd.Flags().GetString("config")
			if err != nil {
				return fmt.Errorf("read --config flag: %w", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			s := newServer(deps, &fl.scanFlags, path, cmd.Flags().Changed("config"),
				cmp.Or(fl.clusterName, fl.kubeContext), info.Version, cmd.ErrOrStderr())
			return s.run(ctx, fl.listen, fl.interval, fl.timeout)
		},
	}
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.StringVar(&fl.listen, "listen", ":8080", "address for /metrics, /healthz and /readyz")
	f.DurationVar(&fl.interval, "interval", time.Hour, "time between scans (minimum 1m)")
	f.DurationVar(&fl.timeout, "scan-timeout", 10*time.Minute, "abort a scan that takes longer than this")
	f.StringVar(&fl.clusterName, "cluster-name", "", `value of the "cluster" label (default: the --context name)`)
	return cmd
}

func checkServeContext(cmd *cobra.Command, fl *serveFlags) error {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("read --config flag: %w", err)
	}
	cfg, err := config.LoadFile(path, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	allowed := cfg.Kube.AllowedContexts
	if len(allowed) == 0 {
		allowed = kube.DefaultAllowedContexts
	}
	return kube.CheckContext(fl.kubeContext, allowed)
}

// server holds the latest rendered snapshot; scans replace it, HTTP handlers only read it.
type server struct {
	deps       Deps
	fl         *scanFlags
	configPath string
	mustExist  bool
	log        io.Writer

	mu    sync.Mutex // guards snap during a scan
	snap  metrics.Snapshot
	body  atomic.Pointer[[]byte]
	ready atomic.Bool
}

func newServer(deps Deps, fl *scanFlags, configPath string, mustExist bool, cluster, version string, log io.Writer) *server {
	s := &server{deps: deps, fl: fl, configPath: configPath, mustExist: mustExist, log: log,
		snap: metrics.Snapshot{Cluster: cluster, Version: version}}
	s.publish()
	return s
}

// run serves HTTP and scans every interval until ctx is cancelled.
func (s *server) run(ctx context.Context, addr string, interval, timeout time.Duration) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	_, _ = fmt.Fprintf(s.log, "trikor serve: listening on %s, scanning every %s\n", ln.Addr(), interval)

	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		s.scanLogged(ctx, timeout)
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(shutCtx); err != nil {
				return fmt.Errorf("shutdown: %w", err)
			}
			return nil
		case err := <-serveErr:
			return fmt.Errorf("serve %s: %w", addr, err)
		case <-tick.C:
		}
	}
}

func (s *server) scanLogged(ctx context.Context, timeout time.Duration) {
	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.scanOnce(scanCtx); err != nil && ctx.Err() == nil {
		_, _ = fmt.Fprintf(s.log, "trikor serve: scan failed (keeping the last result): %v\n", err)
	}
}

// scanOnce runs one gather + recommend and publishes it. On error the previous numbers stay.
func (s *server) scanOnce(ctx context.Context) error {
	start := time.Now()
	d, err := gatherCtx(ctx, s.deps, s.fl, s.configPath, s.mustExist)
	if err == nil && d.rows == nil {
		err = errors.New("serve needs usage data: pass --prometheus or set prometheus.url in config")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.snap.Success = false
		s.snap.ScansFailed++
		s.publish()
		return err
	}
	s.snap.Window = d.window
	s.snap.Containers, s.snap.Workloads = snapshotRows(d)
	s.snap.AllocationLabels = d.cfg.CostAllocation.Labels
	s.snap.ScanTime = time.Now()
	s.snap.ScanDuration = time.Since(start)
	s.snap.Success = true
	s.snap.ScansOK++
	s.publish()
	s.ready.Store(true)
	return nil
}

// snapshotRows converts one scan into metric rows: every scanned container, and every
// workload's recommendation with its bounded skip category.
func snapshotRows(d *clusterData) ([]metrics.Container, []metrics.Workload) {
	cs := make([]metrics.Container, 0, len(d.rows))
	for _, r := range d.rows {
		cs = append(cs, metrics.Container{Workload: r.workload.Ref, Container: r.container.Name,
			Current: r.container.Current, Usage: r.usage, IdleCost: d.idleCost(r)})
	}
	recs := recommendAll(d, policiesFromConfig(d.cfg.Policy))
	ws := make([]metrics.Workload, 0, len(recs))
	for _, rec := range recs {
		w := metrics.Workload{Rec: rec}
		if rec.Skipped {
			w.SkipCategory = recommender.RejectionCategory(string(rec.SkipReason))
		}
		ws = append(ws, w)
	}
	return cs, ws
}

// publish renders the snapshot once, so scrapes are cheap and always see a complete result.
// Callers hold s.mu (newServer runs before any goroutine starts).
func (s *server) publish() {
	var buf bytes.Buffer
	if err := metrics.Render(&buf, s.snap); err != nil {
		_, _ = fmt.Fprintf(s.log, "trikor serve: render metrics: %v\n", err)
		return
	}
	b := buf.Bytes()
	s.body.Store(&b)
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", metrics.ContentType)
		_, _ = w.Write(*s.body.Load())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			http.Error(w, "no successful scan yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	return mux
}
