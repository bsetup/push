package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"bsetup-push/internal/app"
)

// cmdInspect — FR-50: показать состояние установки по её же конфигурации.
// Читает теми же портами, что и рантайм (ADR-0029), сервером не становится и
// ничего не изменяет — подкоманд, правящих арендатора или историю, у
// bsetup-pushd нет вовсе (docs/architecture.md §6).
func cmdInspect(args []string, stdout, stderr io.Writer) int {
	fs, path := newFlagSet("inspect", stderr)
	o := app.InspectOptions{Out: stdout}
	fs.StringVar(&o.Tenant, "tenant", "", "идентификатор арендатора (обязателен вместе с -channel)")
	fs.StringVar(&o.Channel, "channel", "", "CHANNEL_ID: privateId[:publicId][.signature], несколько — через /")
	fs.BoolVar(&o.History, "history", false, "показать хранящиеся сообщения канала")
	fs.StringVar(&o.Since, "since", "", "курсор докачки: mid, строго после которого показывать историю")
	fs.BoolVar(&o.Presence, "presence", false, "показать метки присутствия по обеим частям канала")
	fs.BoolVar(&o.Processes, "processes", false, "показать живые процессы установки")
	fs.BoolVar(&o.Tenants, "tenants", false, "показать список арендаторов из всех источников")

	cfg, warnings, ok := loadConfig(fs, path, args, stderr)
	if !ok {
		return 1
	}
	printWarnings(stderr, warnings)

	// Диагностика драйверов уходит в stderr, потому что stdout занят отчётом:
	// смешанные потоки сломали бы и чтение глазами, и разбор построчно.
	o.Logger = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	if err := app.Inspect(context.Background(), cfg, o); err != nil {
		fmt.Fprintf(stderr, "inspect: %v\n", err)
		return 1
	}
	return 0
}
