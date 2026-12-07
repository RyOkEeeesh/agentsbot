// reviewbot は Forgejo の webhook でレビュー依頼を受け、PR をレビューして投稿する。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/pipeline"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/queue"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/webhook"
)

type config struct {
	Listen        string
	ForgejoURL    string
	ForgejoToken  string
	WebhookSecret string
	Reviewer      string
	LogLevel      slog.Level
}

func loadConfig() (config, error) {
	c := config{
		Listen:        getenv("REVIEWBOT_LISTEN", ":8080"),
		ForgejoURL:    getenv("REVIEWBOT_FORGEJO_URL", "https://forgejo.kaji.fyi"),
		ForgejoToken:  os.Getenv("REVIEWBOT_FORGEJO_TOKEN"),
		WebhookSecret: os.Getenv("REVIEWBOT_WEBHOOK_SECRET"),
		Reviewer:      getenv("REVIEWBOT_REVIEWER", "reviewer"),
	}
	if err := c.LogLevel.UnmarshalText([]byte(getenv("REVIEWBOT_LOG_LEVEL", "info"))); err != nil {
		return c, fmt.Errorf("REVIEWBOT_LOG_LEVEL: %w", err)
	}
	if c.ForgejoToken == "" {
		return c, errors.New("REVIEWBOT_FORGEJO_TOKEN is required")
	}
	if len(c.WebhookSecret) < 16 {
		return c, errors.New("REVIEWBOT_WEBHOOK_SECRET is required (16 文字以上)")
	}
	return c, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "reviewbot:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fc := forge.NewForgejo(cfg.ForgejoURL, cfg.ForgejoToken, &http.Client{Timeout: 60 * time.Second})
	pl := pipeline.New(fc, log)
	q := queue.New()
	queueDone := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(queueDone)
	}()

	mux := http.NewServeMux()
	mux.Handle("POST /webhook/forgejo", &webhook.ForgejoHandler{
		Secret:   []byte(cfg.WebhookSecret),
		Reviewer: cfg.Reviewer,
		Log:      log,
		Enqueue: func(ev webhook.Event) {
			q.Submit(ev.Ref.Key(), func(ctx context.Context) { pl.Handle(ctx, ev) })
		},
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Listen, "forgejo", cfg.ForgejoURL, "reviewer", cfg.Reviewer)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	<-queueDone
	return err
}
