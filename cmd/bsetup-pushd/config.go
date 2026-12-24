package main

import (
	"fmt"
	"io"
	"strings"

	"bsetup-push/internal/config"
)

func cmdConfig(args []string, stdout, stderr io.Writer) int {
	cfg, warnings, code, ok := loadConfig(configFlags(stderr), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	fmt.Fprintln(stdout, "конфигурация корректна")
	printFiles(stdout, cfg.Files())
	fmt.Fprintf(stdout, "режим: %s\n", cfg.Server.Mode)
	for _, s := range cfg.ResolvedSources() {
		printSource(stdout, s)
	}
	for _, t := range cfg.ResolvedTenants() {
		printTenant(stdout, t)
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

func printFiles(w io.Writer, files []string) {
	fmt.Fprintln(w, "файлы:")
	for _, f := range files {
		fmt.Fprintf(w, "  %s\n", f)
	}
}

func printSource(w io.Writer, s config.ResolvedSource) {
	var details []string
	if s.DSN != "" {
		details = append(details, "dsn: "+s.DSN)
	}
	if s.Retention > 0 {
		details = append(details, "retention: "+s.Retention.String())
	}
	if len(details) == 0 {
		fmt.Fprintf(w, "%s: %s\n", s.Label, s.Name)
		return
	}
	fmt.Fprintf(w, "%s: %s (%s)\n", s.Label, s.Name, strings.Join(details, ", "))
}

func printTenant(w io.Writer, t config.ResolvedTenant) {
	line := fmt.Sprintf("арендатор %s: %s", t.ID, t.Origin)
	if t.KeyFile != "" {
		line += ", ключ из файла " + t.KeyFile
	}
	if t.PublishAuth != "" {
		line += ", публикация " + t.PublishAuth
	}
	if t.PublishSecretFile != "" {
		line += ", секрет из файла " + t.PublishSecretFile
	}
	if !t.Enabled {
		line += ", выключен"
	}
	fmt.Fprintln(w, line)
}
