package main

import (
	"os"
	"testing"
)

func TestLoadConfigFallbackModel(t *testing.T) {
	t.Setenv("REVIEWBOT_FORGEJO_TOKEN", "tok")
	t.Setenv("REVIEWBOT_WEBHOOK_SECRET", "0123456789abcdef")

	t.Run("default", func(t *testing.T) {
		// Setenv してから消すと、テストの後に元の値へ戻る
		t.Setenv("REVIEWBOT_FALLBACK_MODEL", "")
		_ = os.Unsetenv("REVIEWBOT_FALLBACK_MODEL")
		t.Setenv("REVIEWBOT_FALLBACK_EFFORT", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "claude-sonnet-5-6" {
			t.Errorf("FallbackModel = %q, want claude-sonnet-5-6", cfg.FallbackModel)
		}
		if cfg.FallbackEffort != "medium" {
			t.Errorf("FallbackEffort = %q, want medium", cfg.FallbackEffort)
		}
	})

	t.Run("override", func(t *testing.T) {
		t.Setenv("REVIEWBOT_FALLBACK_MODEL", "custom-model")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "custom-model" {
			t.Errorf("FallbackModel = %q, want custom-model", cfg.FallbackModel)
		}
	})

	t.Run("empty disables fallback", func(t *testing.T) {
		t.Setenv("REVIEWBOT_FALLBACK_MODEL", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "" {
			t.Errorf("FallbackModel = %q, want empty", cfg.FallbackModel)
		}
	})
}
