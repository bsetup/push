package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"bsetup-push/internal/app"
)

func cmdInspect(args []string, stdout, stderr io.Writer) int {
	o := app.InspectOptions{Out: stdout}
	cfg, warnings, code, ok := loadConfig(inspectFlags(stderr, &o), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	// Диагностика идёт в stderr, чтобы не смешиваться с отчётом stdout.
	o.Logger = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	if err := app.Inspect(context.Background(), cfg, o); err != nil {
		fmt.Fprintf(stderr, "inspect: %v\n", err)
		return exitFail
	}
	return exitOK
}
