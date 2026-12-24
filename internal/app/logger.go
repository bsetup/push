package app

import (
	"fmt"
	"io"
	"log/slog"
	"os"

	"bsetup-push/internal/config"
)

func newLogger(cfg config.Log, stdout io.Writer) (*slog.Logger, func() error, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, nil, fmt.Errorf("log.level: %w", err)
	}
	if cfg.Format != "text" && cfg.Format != "json" {
		return nil, nil, fmt.Errorf("log.format = %q — допустимы text, json", cfg.Format)
	}

	out := stdout
	closeLog := func() error { return nil }
	if cfg.File != "" {
		f, err := os.OpenFile(cfg.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("log.file: %w", err)
		}
		out = io.MultiWriter(stdout, f)
		closeLog = f.Close
	}

	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	if cfg.Format == "text" {
		handler = slog.NewTextHandler(out, opts)
	} else {
		handler = slog.NewJSONHandler(out, opts)
	}
	return slog.New(handler), closeLog, nil
}
