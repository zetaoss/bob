// bob (Backend Of Backend) is the in-cluster app server for zengine.
// It serves features directly (/search, /runbox, ...) and forwards the rest to upstream services (proxies).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"bob/internal/adsense"
	"bob/internal/cloudflare"
	"bob/internal/config"
	"bob/internal/google"
	"bob/internal/logging"
	"bob/internal/metrics"
	"bob/internal/proxy"
	"bob/internal/runbox"
	"bob/internal/search"
	"bob/internal/stats"
)

func main() {
	configPath := flag.String("config", "config.yaml", "Path to a YAML config file, or a directory of them")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: bob [-config path] [worker | pull-images]\n\n"+
			"Without a command, bob serves HTTP. worker collects the stats that bob serves at /stats/. pull-images pulls the runbox images the Docker host does not\n"+
			"have yet and exits (run it in an init container before bob serves /runbox/).\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() > 1 || (flag.NArg() == 1 && flag.Arg(0) != "pull-images" && flag.Arg(0) != "worker") {
		flag.Usage()
		os.Exit(2)
	}

	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		fatal(slog.Default(), "failed to load config", err)
	}
	logger := logging.New(os.Stderr, cfg.Server.LogLevel)
	slog.SetDefault(logger)

	redactedCfg, err := config.RedactedYAML(cfg)
	if err != nil {
		fatal(logger, "failed to render startup config", err)
	}
	logger.Info("loaded config", "config", redactedCfg)

	if flag.Arg(0) == "pull-images" {
		pullImages(cfg, logger)
		return
	}
	if flag.Arg(0) == "worker" {
		runWorker(cfg, logger)
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown route", "path": r.URL.Path})
	})

	if cfg.Search.Enabled() {
		engines := search.Engines(cfg.Search)
		engineNames := make([]string, len(engines))
		for i, e := range engines {
			engineNames[i] = e.Name
		}
		mux.Handle("/search/", http.StripPrefix("/search", search.NewHandler(engines, logger)))
		logger.Info("route", "path", "/search/", "handler", "search", "engines", engineNames)
	}

	var metricsHandler *metrics.Handler
	if cfg.Metrics.Enabled() {
		metricsHandler = metrics.NewHandler(cfg.Metrics, logger)
		metricNames := make([]string, 0, len(cfg.Metrics.Queries))
		for name := range cfg.Metrics.Queries {
			metricNames = append(metricNames, name)
		}
		slices.Sort(metricNames)
		mux.Handle("/metrics/", http.StripPrefix("/metrics", metricsHandler))
		logger.Info("route", "path", "/metrics/", "handler", "metrics", "prometheus", cfg.Metrics.Prometheus, "metrics", metricNames)
	}

	if cfg.Cloudflare.Enabled() {
		mux.Handle("/cloudflare/", http.StripPrefix("/cloudflare", cloudflare.NewHandler(cfg.Cloudflare, logger)))
		logger.Info("route", "path", "/cloudflare/", "handler", "cloudflare")
	}

	if cfg.Google.Enabled() {
		g, err := google.NewHandler(cfg.Google, logger)
		if err != nil {
			fatal(logger, "failed to initialize google", err)
		}
		if cfg.Google.GAPropertyID != "" {
			mux.Handle("/ga/", http.StripPrefix("/ga", g.GA()))
			logger.Info("route", "path", "/ga/", "handler", "google analytics", "property", cfg.Google.GAPropertyID)
		}
		if cfg.Google.GSCSiteURL != "" {
			mux.Handle("/gsc/", http.StripPrefix("/gsc", g.GSC()))
			logger.Info("route", "path", "/gsc/", "handler", "search console", "site", cfg.Google.GSCSiteURL)
		}
		if cfg.Google.BillingEnabled() {
			mux.Handle("/gcp/", http.StripPrefix("/gcp", g.GCP()))
			logger.Info("route", "path", "/gcp/", "handler", "google cloud costs", "table", cfg.Google.BillingTable)
		}
	}

	if cfg.AdSense.Enabled() {
		mux.Handle("/adsense/", http.StripPrefix("/adsense", adsense.NewHandler(cfg.AdSense, logger)))
		logger.Info("route", "path", "/adsense/", "handler", "adsense")
	}

	if cfg.Runbox.Enabled() {
		rb, err := runbox.NewHandler(cfg.Runbox, logger)
		if err != nil {
			fatal(logger, "failed to initialize runbox", err)
		}
		mux.Handle("/runbox/", http.StripPrefix("/runbox", rb))
		logger.Info("route", "path", "/runbox/", "handler", "runbox", "docker", cfg.Runbox.DockerHost, "runcontainers", runbox.RuncontainersVersion())
	}

	if cfg.Stats.Enabled() {
		st, err := stats.New(cfg.Stats, metricsHandler.Query, logger)
		if err != nil {
			fatal(logger, "failed to initialize stats", err)
		}
		mux.Handle("/stats/", http.StripPrefix("/stats", st))
		logger.Info("route", "path", "/stats/", "handler", "stats", "mysql", cfg.Stats.MySQL.Addr, "database", cfg.Stats.MySQL.Database)
	}

	names := make([]string, 0, len(cfg.Proxies))
	for name := range cfg.Proxies {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		h, err := proxy.New(name, cfg.Proxies[name], logger)
		if err != nil {
			fatal(logger, "failed to initialize proxy", err)
		}
		mux.Handle("/"+name+"/", h)
		logger.Info("route", "path", "/"+name+"/", "upstream", cfg.Proxies[name])
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	serve(ctx, cfg, logger, mux)
}

func serve(ctx context.Context, cfg *config.Config, logger *slog.Logger, mux *http.ServeMux) {
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           logging.Middleware(logger, mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	logger.Info("starting bob", "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatal(logger, "server error", err)
	}
}

// runWorker collects the stats and serves only /healthz.
func runWorker(cfg *config.Config, logger *slog.Logger) {
	if !cfg.Stats.Enabled() || !cfg.Metrics.Enabled() {
		fatal(logger, "nothing to collect", errors.New("bob worker needs stats and metrics in the config"))
	}
	st, err := stats.New(cfg.Stats, metrics.NewHandler(cfg.Metrics, logger).Query, logger)
	if err != nil {
		fatal(logger, "failed to initialize stats", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() { st.Run(ctx); close(done) }()
	logger.Info("collecting", "mysql", cfg.Stats.MySQL.Addr, "database", cfg.Stats.MySQL.Database, "series", st.Names())
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	serve(ctx, cfg, logger, mux)
	<-done
}

func healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// pullImages pulls the runbox images and exits non-zero if any is not pulled, so an init container running it
// keeps bob from starting until the Docker host has every image.
func pullImages(cfg *config.Config, logger *slog.Logger) {
	if !cfg.Runbox.Enabled() {
		logger.Info("runbox is disabled: no images to pull")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	start := time.Now()
	logger.Info("pulling runbox images", "runcontainers", runbox.RuncontainersVersion(), "images", len(runbox.Images()))
	if err := runbox.PullImages(ctx, cfg.Runbox, logger); err != nil {
		fatal(logger, "failed to pull runbox images", err)
	}
	logger.Info("pulled runbox images", "seconds", int(time.Since(start).Seconds()))
}

func fatal(l *slog.Logger, msg string, err error) {
	l.Error(msg, "err", err)
	os.Exit(1)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
