// Команда bsetup-pushd — совместимая замена push-сервера Bitrix.
//
// Подкоманды: serve — запуск сервера, config — разбор и валидация
// конфигурации без открытия сети, version — версия сборки. Подкоманда
// inspect добавляется в шаге 14; управления арендаторами из CLI нет
// (architecture.md §6).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"bsetup-push/internal/app"
	"bsetup-push/internal/config"
	"bsetup-push/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run — тестируемое ядро команды: разбирает подкоманду и возвращает код
// выхода процесса, не трогая глобального состояния.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version.String())
		return 0
	case "config":
		return cmdConfig(args[1:], stdout, stderr)
	case "serve":
		return cmdServe(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "неизвестная подкоманда %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `использование: bsetup-pushd <подкоманда> [флаги]

  serve   -config <файл>   запустить сервер
  config  -config <файл>   разобрать и провалидировать конфигурацию без запуска
  version                  показать версию сборки
`)
}

// loadConfig разбирает флаги подкоманды и конфигурацию. Предупреждения
// валидатора печатаются здесь — они обязаны быть видны и в config, и при
// отказе; при успешном разборе их же получает лог serve.
func loadConfig(name string, args []string, stderr io.Writer) (config.Config, []string, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "путь к TOML-файлу конфигурации")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, nil, false
	}
	if *path == "" {
		fmt.Fprintf(stderr, "%s: не задан -config <файл>\n", name)
		return config.Config{}, nil, false
	}
	cfg, warnings, err := config.Load(*path)
	if err != nil {
		printWarnings(stderr, warnings)
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return config.Config{}, nil, false
	}
	return cfg, warnings, true
}

func printWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "предупреждение: %s\n", warning)
	}
}

// cmdConfig — FR-49 в базовой форме: разбор и валидация без сети, печать
// выбранного пресета и итогового набора драйверов. Полная форма (все
// источники конфигурации) — в шаге 14.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	cfg, warnings, ok := loadConfig("config", args, stderr)
	if !ok {
		return 1
	}
	printWarnings(stderr, warnings)
	fmt.Fprintf(stdout, "конфигурация корректна\nрежим: %s\nstore: %s\nbus: %s\npresence: %s\n",
		cfg.Server.Mode, cfg.Store.Name, cfg.Bus.Name, cfg.Presence.Name)
	return 0
}

// cmdServe — то же, что config, плюс запуск: предупреждения уходят в лог
// внутри app.Run, сигналы и graceful shutdown — там же.
func cmdServe(args []string, stdout, stderr io.Writer) int {
	cfg, warnings, ok := loadConfig("serve", args, stderr)
	if !ok {
		return 1
	}
	if err := app.Run(context.Background(), cfg, warnings, stdout); err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return 1
	}
	return 0
}
