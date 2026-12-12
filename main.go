// Command payflow runs the PayFlow API and/or its background workers.
//
//	go run .                # api + workers in one process (default)
//	go run . -role=api      # HTTP API only
//	go run . -role=worker   # workers only (initiator, status poller, webhooks, ...)
//
// Configuration comes from environment variables, optionally loaded from a .env file
// in the working directory (real environment variables win). With no configuration at
// all it expects Postgres at postgres://payflow:payflow@localhost:5432/payflow.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/example/payflow/internal/api"
	"github.com/example/payflow/internal/cache"
	"github.com/example/payflow/internal/config"
	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/jobs"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/payments"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
	"github.com/example/payflow/internal/webhook"
)

// loadDotEnv reads KEY=VALUE lines from path into the process environment without
// overriding variables that are already set. Supports comments, quotes and
// "export " prefixes. It exists so `go run .` needs no shell setup.
func loadDotEnv(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 { // inline comment on an unquoted value
			v = strings.TrimSpace(v[:i])
		}
		if k == "" || os.Getenv(k) != "" || v == "" {
			continue
		}
		os.Setenv(k, v)
		n++
	}
	return n, nil
}

func main() {
	role := flag.String("role", "all", "all | api | worker")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if n, err := loadDotEnv(".env"); err == nil {
		log.Info("loaded .env", "vars", n)
	}
	cfg := config.Load()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, *role, log); err != nil {
		log.Error("fatal", "err", strings.SplitN(err.Error(), "\n", 2)[0])
		fmt.Fprintf(os.Stderr, "\nERROR: %v\n", err) // full, readable text (the JSON log line keeps only the first line)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, role string, log *slog.Logger) error {
	database, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("%w\n\nPayFlow needs PostgreSQL. If you have Docker, start one with this single command:\n"+
			"  docker run -d --name payflow-pg -e POSTGRES_USER=payflow -e POSTGRES_PASSWORD=payflow -e POSTGRES_DB=payflow -p 5432:5432 postgres:16\n"+
			"(if that says the port or name is already in use, a PayFlow database may already be running: try `docker ps`)\n"+
			"or point DATABASE_URL at an existing server (see .env.example)", err)
	}
	defer database.Close()
	if err := db.Migrate(ctx, database); err != nil {
		return err
	}

	var c cache.Cache = cache.Noop{}
	if cfg.RedisURL != "" {
		r, err := cache.NewRedis(cfg.RedisURL, log)
		if err != nil {
			return err
		}
		defer r.Close()
		c = r
		log.Info("redis enabled")
	} else {
		log.Info("redis disabled; postgres is the only idempotency store")
	}

	// Providers. The bank is always simulated; M-Pesa is simulated unless
	// PROVIDER_MODE=daraja, in which case the real sandbox is used.
	providers := map[string]provider.Provider{}
	sims := map[string]*provider.Sim{}
	simCfg := provider.SimConfig{
		MinDelay: cfg.Sim.MinDelay, MaxDelay: cfg.Sim.MaxDelay,
		FailRate: cfg.Sim.FailRate, DuplicateRate: cfg.Sim.DuplicateRate, DropRate: cfg.Sim.DropRate,
	}
	addSim := func(name string) {
		s := provider.NewSim(name, simCfg, cfg.CallbackURL(name))
		s.Log = log
		providers[name], sims[name] = s, s
	}
	addSim("bank")
	if cfg.ProviderMode == "daraja" {
		var cert []byte
		if cfg.MPesa.CertPath != "" {
			if cert, err = os.ReadFile(cfg.MPesa.CertPath); err != nil {
				return fmt.Errorf("MPESA_CERT_PATH: %w", err)
			}
		}
		providers["mpesa"] = provider.NewMPesa(provider.MPesaConfig{
			InitiatorName: cfg.MPesa.InitiatorName, InitiatorPassword: cfg.MPesa.InitiatorPassword, CertPEM: cert,
			BaseURL: cfg.MPesa.BaseURL, ConsumerKey: cfg.MPesa.ConsumerKey, ConsumerSecret: cfg.MPesa.ConsumerSecret,
			ShortCode: cfg.MPesa.ShortCode, PassKey: cfg.MPesa.PassKey, CallbackURL: cfg.CallbackURL("mpesa"),
		})
		log.Info("m-pesa: using Daraja", "base", cfg.MPesa.BaseURL)
	} else {
		addSim("mpesa")
		log.Info("m-pesa: simulated")
	}

	settings := payments.DefaultSettings()
	settings.Currency, settings.PollInterval = cfg.Currency, cfg.PollInterval
	svc := payments.New(database, providers, c, log, settings)
	reconSvc := &recon.Service{DB: database, Providers: providers}
	dispatcher := webhook.NewDispatcher(database, log, cfg.WebhookMaxAttempts, cfg.AllowPrivateWebhooks)

	metrics.Default.AddCollector(metrics.DBCollector(database, 5*time.Second))

	// Bind the port FIRST: if it is taken, exit before any worker has started.
	var ln net.Listener
	if role == "all" || role == "api" {
		ln, err = net.Listen("tcp", cfg.HTTPAddr)
		if err != nil {
			return portInUseHelp(runtime.GOOS, cfg.HTTPAddr, err)
		}
		defer ln.Close()
	}

	var wg sync.WaitGroup
	if role == "all" || role == "worker" {
		wg.Add(3)
		pol := jobs.DefaultRetention()
		pol.DeliveredWebhooks = time.Duration(cfg.RetentionDays) * 24 * time.Hour
		go func() {
			defer wg.Done()
			jobs.Run(ctx, jobs.Config{
				DB: database, Recon: reconSvc, Payments: svc, Currency: cfg.Currency, Providers: providers, Log: log,
				SettlementEvery: cfg.SettlementEvery, BillingEvery: cfg.BillingEvery, MonitoringEvery: cfg.MonitoringEvery,
				InvariantsEvery: cfg.InvariantCheckEvery, ReconEvery: cfg.ReconEvery,
				RetentionEvery: cfg.RetentionEvery, Retention: pol,
			})
		}()
		go func() { defer wg.Done(); svc.RunWorkers(ctx) }()
		go func() { defer wg.Done(); dispatcher.Run(ctx) }()
	}

	var srv *http.Server
	if role == "all" || role == "api" {
		s := &api.Server{
			DB: database, Payments: svc, Recon: reconSvc, Cache: c, Cfg: cfg, Log: log,
			Providers: providers, Sims: sims,
		}
		srv = &http.Server{
			Addr: cfg.HTTPAddr, Handler: s.Handler(),
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		}
		log.Info("listening", "addr", ln.Addr().String(), "role", role)
		fmt.Fprint(os.Stderr, banner(runtime.GOOS, cfg.HTTPAddr, cfg.AdminToken, cfg.ProviderMode != "daraja"))
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("http server", "err", err)
				os.Exit(1)
			}
		}()
	}

	<-ctx.Done()
	log.Info("shutting down")
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}
	wg.Wait()
	return nil
}
