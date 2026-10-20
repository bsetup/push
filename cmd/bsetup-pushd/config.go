package main

import (
	"fmt"
	"io"
	"strings"

	"bsetup-push/internal/config"
)

// cmdConfig — FR-49: разбор и валидация конфигурации без сети и печать
// итогового набора: источников состояния и адресов, которые процесс займёт.
// Печатается то, что разрешилось из всех четырёх слоёв приоритета
// (docs/configuration.md §6), а не то, что записано в файле: адрес хранилища
// и адрес слушателя правят и переменной окружения, и по файлу узнать, куда
// пойдёт процесс, тогда нельзя (П6-09).
//
// Сети здесь нет вовсе — ни биндинга слушателей, ни подключения к драйверам:
// config запускают на машине, с которой ни СУБД, ни Redis могут быть
// недоступны, и отказ проверки конфигурации по этой причине был бы ложным.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	cfg, warnings, code, ok := loadConfig(configFlags(stderr), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	fmt.Fprintf(stdout, "конфигурация корректна\nрежим: %s\n", cfg.Server.Mode)
	for _, s := range cfg.ResolvedSources() {
		printSource(stdout, s)
	}
	for i, l := range cfg.Listeners {
		routes := strings.Join(l.Routes, ", ")
		if l.TLS.CertFile != "" {
			routes += ", TLS"
		}
		fmt.Fprintf(stdout, "listener[%d]: %s — %s\n", i, l.Address, routes)
	}
	if cfg.Observability.Address == "" {
		fmt.Fprintln(stdout, "observability: выключен")
	} else {
		fmt.Fprintf(stdout, "observability: %s\n", cfg.Observability.Address)
	}
	return exitOK
}

func printSource(w io.Writer, s config.ResolvedSource) {
	if s.DSN == "" {
		fmt.Fprintf(w, "%s: %s\n", s.Label, s.Name)
		return
	}
	fmt.Fprintf(w, "%s: %s (dsn: %s)\n", s.Label, s.Name, s.DSN)
}
