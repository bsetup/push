package main

import (
	"fmt"
	"io"

	"bsetup-push/internal/config"
)

// cmdConfig — FR-49: разбор и валидация конфигурации без сети и печать
// итогового набора источников состояния. Печатается то, что разрешилось из
// всех четырёх слоёв приоритета (docs/configuration.md §6), а не то, что
// записано в файле: адрес хранилища правят и переменной окружения, и по файлу
// узнать, куда пойдёт процесс, тогда нельзя.
//
// Сети здесь нет вовсе — ни биндинга слушателей, ни подключения к драйверам:
// config запускают на машине, с которой ни СУБД, ни Redis могут быть
// недоступны, и отказ проверки конфигурации по этой причине был бы ложным.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	fs, path := newFlagSet("config", stderr)
	cfg, warnings, ok := loadConfig(fs, path, args, stderr)
	if !ok {
		return 1
	}
	printWarnings(stderr, warnings)

	fmt.Fprintf(stdout, "конфигурация корректна\nрежим: %s\n", cfg.Server.Mode)
	for _, s := range cfg.ResolvedSources() {
		printSource(stdout, s)
	}
	return 0
}

func printSource(w io.Writer, s config.ResolvedSource) {
	if s.DSN == "" {
		fmt.Fprintf(w, "%s: %s\n", s.Label, s.Name)
		return
	}
	fmt.Fprintf(w, "%s: %s (dsn: %s)\n", s.Label, s.Name, s.DSN)
}
