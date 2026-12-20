package main

import (
	"os"
	"testing"
)

func TestLoadConfigFallbackModel(t *testing.T) {
	t.Setenv("FIXBOT_FORGEJO_TOKEN", "tok")
	t.Setenv("FIXBOT_WEBHOOK_SECRET", "0123456789abcdef")

	t.Run("default", func(t *testing.T) {
		t.Setenv("FIXBOT_FALLBACK_MODEL", "")
		_ = os.Unsetenv("FIXBOT_FALLBACK_MODEL")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "gemini-helium-high" {
			t.Errorf("FallbackModel = %q, want gemini-helium-high", cfg.FallbackModel)
		}
	})

	t.Run("override", func(t *testing.T) {
		t.Setenv("FIXBOT_FALLBACK_MODEL", "custom-model")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "custom-model" {
			t.Errorf("FallbackModel = %q, want custom-model", cfg.FallbackModel)
		}
	})

	t.Run("empty disables fallback", func(t *testing.T) {
		t.Setenv("FIXBOT_FALLBACK_MODEL", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.FallbackModel != "" {
			t.Errorf("FallbackModel = %q, want empty", cfg.FallbackModel)
		}
	})
}
