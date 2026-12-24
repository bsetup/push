package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"bsetup-push/internal/app"
)

// cmdInspect — FR-50: показать состояние установки по её же конфигурации.
// Читает теми же портами, что и рантайм (ADR-0029), слушателей не открывает и
// ничего не изменяет: подкоманд, правящих арендатора или историю, у
// bsetup-pushd нет (site/content/docs/architecture/README.md §6).
func cmdInspect(args []string, stdout, stderr io.Writer) int {
	o := app.InspectOptions{Out: stdout}
	cfg, warnings, code, ok := loadConfig(inspectFlags(stderr, &o), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	// Диагностика драйверов уходит в stderr, потому что stdout занят отчётом:
	// смешанные потоки сломали бы и чтение глазами, и разбор построчно.
	o.Logger = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	if err := app.Inspect(context.Background(), cfg, o); err != nil {
		fmt.Fprintf(stderr, "inspect: %v\n", err)
		return exitFail
	}
	return exitOK
}
