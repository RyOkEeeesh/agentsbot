// fixbot は PR の担当者に fixer が追加されたら、未解消のレビューの指摘を Claude Code に直させて head ブランチに push する。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/fix"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/queue"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

type config struct {
	Listen        string
	ForgejoURL    string
	ForgejoToken  string
	WebhookSecret string
	Fixer         string
	Reviewer      string
	LogLevel      slog.Level
	OrcaBin       string
	ClaudeBin     string
	Model         string
	Effort        string
	FallbackModel string // claude が使えないときにフォールバックする agy のモデル。空なら無効
	Timeout       time.Duration
	Workers       int
}

func loadConfig() (config, error) {
	c := config{
		Listen:        getenv("FIXBOT_LISTEN", ":8081"),
		ForgejoURL:    getenv("FIXBOT_FORGEJO_URL", "https://forgejo.kaji.fyi"),
		ForgejoToken:  os.Getenv("FIXBOT_FORGEJO_TOKEN"),
		WebhookSecret: os.Getenv("FIXBOT_WEBHOOK_SECRET"),
		Fixer:         getenv("FIXBOT_FIXER", "fixer"),
		Reviewer:      getenv("FIXBOT_REVIEWER", "reviewer"),
		OrcaBin:       getenv("FIXBOT_ORCA_BIN", "orca"),
		ClaudeBin:     getenv("FIXBOT_CLAUDE_BIN", "claude"),
		Model:         getenv("FIXBOT_MODEL", "claude-sonnet-5-6"),
		Effort:        getenv("FIXBOT_EFFORT", "high"),
		FallbackModel: "gemini-helium-high",
	}
	if v, ok := os.LookupEnv("FIXBOT_FALLBACK_MODEL"); ok {
		c.FallbackModel = v
	}
	if err := c.LogLevel.UnmarshalText([]byte(getenv("FIXBOT_LOG_LEVEL", "info"))); err != nil {
		return c, fmt.Errorf("FIXBOT_LOG_LEVEL: %w", err)
	}
	var err error
	if c.Timeout, err = time.ParseDuration(getenv("FIXBOT_TIMEOUT", "30m")); err != nil || c.Timeout <= 0 {
		return c, fmt.Errorf("FIXBOT_TIMEOUT: 正の時間（例: 30m）を指定してください")
	}
	if c.Workers, err = strconv.Atoi(getenv("FIXBOT_WORKERS", "1")); err != nil || c.Workers <= 0 {
		return c, errors.New("FIXBOT_WORKERS: 正の整数を指定してください")
	}
	if c.ForgejoToken == "" {
		return c, errors.New("FIXBOT_FORGEJO_TOKEN is required")
	}
	if len(c.WebhookSecret) < 16 {
		return c, errors.New("FIXBOT_WEBHOOK_SECRET is required (16 文字以上)")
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
		fmt.Fprintln(os.Stderr, "fixbot:", err)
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
	var agent fix.Agent = &fix.OrcaAgent{
		Orca:   runner.NewOrca(cfg.OrcaBin, "", cfg.Timeout, log), // モデルは claude 側で指定する
		Claude: cfg.ClaudeBin, Model: cfg.Model, Effort: cfg.Effort,
		Author: cfg.Fixer, Email: cfg.Fixer + "@noreply.forgejo.kaji.fyi",
	}
	if cfg.FallbackModel != "" {
		agent = &fix.FallbackAgent{
			Primary: agent,
			Fallback: &fix.OrcaAgent{
				Orca:   runner.NewOrca(cfg.OrcaBin, cfg.FallbackModel, cfg.Timeout, log),
				Author: cfg.Fixer, Email: cfg.Fixer + "@noreply.forgejo.kaji.fyi",
			},
			Log: log,
		}
	}
	pl := &fix.Pipeline{
		Forge:    fc,
		Agent:    agent,
		Pusher:   fix.ForgejoPusher{BaseURL: cfg.ForgejoURL, Login: cfg.Fixer, Token: cfg.ForgejoToken},
		Fixer:    cfg.Fixer,
		Reviewer: cfg.Reviewer,
		Log:      log,
	}
	q := queue.New()
	q.Workers = cfg.Workers
	// 修正中に別の人が担当者に足されても同じ通知が来るので、実行中の修正は止めない
	q.NoCancel = true
	// 停止したとき待機中だった PR も、担当を外して中断をコメントする（もう一度追加しても通知が来ないため）
	q.RunPendingOnStop = true
	board := status.New("fixbot", cfg.Workers)
	queueDone := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(queueDone)
	}()

	mux := http.NewServeMux()
	mux.Handle("POST /webhook/forgejo", &webhook.ForgejoHandler{
		Secret: []byte(cfg.WebhookSecret),
		Parse: func(h string, b []byte) (webhook.Event, error) {
			return webhook.ParseForgejoFix(h, b, cfg.Fixer)
		},
		Log: log,
		Enqueue: func(ev webhook.Event) {
			board.Submit(q, ev.Ref.Key(), ev.Job(), func(ctx context.Context) { pl.Handle(ctx, ev) })
		},
	})
	board.Register(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		// 停止で、つながったままの /status/events を終わらせる
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Listen, "forgejo", cfg.ForgejoURL, "fixer", cfg.Fixer, "reviewer", cfg.Reviewer, "model", cfg.Model, "effort", cfg.Effort, "fallback_model", cfg.FallbackModel, "timeout", cfg.Timeout, "workers", cfg.Workers)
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
