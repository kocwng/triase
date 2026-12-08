package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"triase/internal/hook"
	"triase/internal/llm"
	"triase/internal/pipeline"
	"triase/internal/privacy"
	"triase/internal/rules"
	"triase/internal/server"
	"triase/internal/store/sqlite"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	setupLogging()

	strategy, err := pipeline.ParseStrategy(env("STRATEGY", "twopass"))
	if err != nil {
		log.Fatal(err)
	}
	cfg := pipeline.Config{
		Strategy:         strategy,
		Workers:          envInt("WORKERS", 4),
		QueueSize:        envInt("QUEUE", 500),
		SLA:              envDur("SLA", 30*time.Second),
		CallTimeout:      envDur("CALL_TIMEOUT", 20*time.Second),
		Retries:          envInt("RETRIES", 2),
		BreakerThreshold: envInt("BREAKER_THRESHOLD", 5),
		BreakerCooldown:  envDur("BREAKER_COOLDOWN", 5*time.Second),
		LatencyPrior:     envDur("LATENCY_PRIOR", 0),
	}
	client := &llm.Client{
		BaseURL:    env("LLM_URL", "http://127.0.0.1:8091"),
		Model:      env("LLM_MODEL", "gemma-3-4b-it"),
		HTTP:       &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
		UseSchema:  env("LLM_SCHEMA", "true") == "true",
		MaxRepairs: envInt("LLM_REPAIRS", 1),
		MaxTokens:  envInt("LLM_MAX_TOKENS", 320),
	}
	if env("MERGE", "true") == "true" {
		cfg.Finalize = rules.Merge
	}

	/*
		Tanpa DB_PATH semuanya di memory, sama seperti waktu load test di
		README. Untuk dipakai sungguhan DB_PATH wajib di-set, kalau tidak
		queue dan hasil triage hilang setiap kali service restart.
	*/
	var outbox hook.Outbox = &hook.MemOutbox{}
	if path := env("DB_PATH", ""); path != "" {
		db, err := sqlite.Open(path)
		if err != nil {
			log.Fatalf("open %s: %v", path, err)
		}
		defer db.Close()
		cfg.Store, outbox = db, db
	} else {
		slog.Warn("DB_PATH is empty: tickets live in memory and are lost on restart")
	}

	var dispatcher *hook.Dispatcher
	if u := env("CALLBACK_URL", ""); u != "" {
		dispatcher = &hook.Dispatcher{URL: u, Secret: []byte(env("CALLBACK_SECRET", "")), Outbox: outbox}
		if len(dispatcher.Secret) == 0 {
			log.Fatal("CALLBACK_URL is set but CALLBACK_SECRET is empty")
		}
	}

	scfg := server.Config{
		APIToken:         env("API_TOKEN", ""),
		AdminToken:       env("ADMIN_TOKEN", ""),
		MetricsToken:     env("METRICS_TOKEN", ""),
		WebhookSecrets:   webhookSecrets(os.Environ()),
		WebhookTolerance: envDur("WEBHOOK_TOLERANCE", 5*time.Minute),
		Shadow:           env("SHADOW", "false") == "true",
		MaxBody:          int64(envInt("MAX_BODY", 64<<10)),
		MaxMessageRunes:  envInt("MAX_MESSAGE_RUNES", 4000),
		Limiter: &server.Limiter{
			Rate:   envFloat("RATE_LIMIT", 10),
			Burst:  envInt("RATE_BURST", 20),
			Header: env("REAL_IP_HEADER", ""),
		},
	}
	if scfg.APIToken == "" {
		slog.Warn("API_TOKEN is empty: /v1/messages is open to anyone who can reach this port")
	}
	if scfg.AdminToken == "" {
		slog.Info("ADMIN_TOKEN is empty: /admin/* is disabled")
	}

	var srv *server.Server
	cfg.OnChange = func(t *pipeline.Ticket, ev pipeline.Event) { srv.Notify(t, ev) }
	svc := pipeline.New(cfg, client, rules.Triage)
	srv = server.New(scfg, svc, dispatcher)

	if n, err := svc.Recover(); err != nil {
		log.Fatalf("recover pending tickets: %v", err)
	} else if n > 0 {
		slog.Info("re-queued pending tickets from the last run", "count", n)
	}

	bg, stopBG := context.WithCancel(context.Background())
	if dispatcher != nil {
		go dispatcher.Run(bg)
	}
	go srv.PurgeLoop(bg, envDur("RETENTION", 30*24*time.Hour), envDur("PURGE_EVERY", time.Hour))

	addr := env("ADDR", ":8090")
	hs := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		slog.Info("triase listening",
			"addr", addr, "strategy", cfg.Strategy, "workers", cfg.Workers, "queue", cfg.QueueSize,
			"sla", cfg.SLA.String(), "llm", client.BaseURL, "schema", client.UseSchema,
			"store", storeName(cfg.Store), "shadow", scfg.Shadow, "callback", dispatcher != nil,
			"webhook_providers", len(scfg.WebhookSecrets))
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	/*
		Urutan shutdown: tandai tidak ready, beri load balancer sedikit waktu
		untuk berhenti mengirim, tutup HTTP, lalu biarkan call LLM yang
		sedang jalan selesai sampai DRAIN_TIMEOUT. Yang masih di queue tetap
		pending di storage dan diambil lagi waktu boot berikutnya.
	*/
	srv.SetDraining()
	time.Sleep(envDur("SHUTDOWN_DELAY", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	hs.Shutdown(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), envDur("DRAIN_TIMEOUT", 20*time.Second))
	if err := svc.Shutdown(ctx); err != nil {
		slog.Warn("drain timeout, in-flight tickets stay pending", "err", err)
	}
	cancel()
	if dispatcher != nil {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		dispatcher.Flush(ctx)
		cancel()
	}
	stopBG()
	slog.Info("stopped", "queue_left", svc.QueueLen())
}

/*
healthcheck dipakai HEALTHCHECK di Dockerfile. Image-nya distroless tanpa
curl, jadi binary yang sama yang mengecek /readyz miliknya sendiri.
*/
func healthcheck() int {
	_, port, _ := strings.Cut(env("ADDR", ":8090"), ":")
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + port + "/readyz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func setupLogging() {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if env("LOG_LEVEL", "") == "debug" {
		opts.Level = slog.LevelDebug
	}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if env("LOG_FORMAT", "text") == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(privacy.NewHandler(h)))
}

var providerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

/*
webhookSecrets membaca semua env WEBHOOK_SECRET_<NAMA>. Nama provider di
URL adalah <NAMA> dalam huruf kecil, dengan _ diganti -. Contoh:
WEBHOOK_SECRET_QONTAK membuka POST /v1/webhooks/qontak.
*/
func webhookSecrets(environ []string) map[string][]byte {
	out := map[string][]byte{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		name, ok := strings.CutPrefix(k, "WEBHOOK_SECRET_")
		if !ok || v == "" {
			continue
		}
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
		if !providerName.MatchString(name) {
			log.Fatalf("invalid webhook provider name in %s", k)
		}
		if len(v) < 16 {
			log.Fatalf("%s is shorter than 16 characters", k)
		}
		out[name] = []byte(v)
	}
	return out
}

func storeName(s pipeline.Store) string {
	if s == nil {
		return "memory"
	}
	return "sqlite"
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func envFloat(k string, def float64) float64 {
	if v, err := strconv.ParseFloat(env(k, ""), 64); err == nil {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(env(k, "")); err == nil {
		return v
	}
	return def
}
