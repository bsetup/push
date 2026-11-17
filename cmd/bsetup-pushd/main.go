// Команда bsetup-pushd — совместимая замена push-сервера Bitrix.
//
// Подкоманды: serve — запуск сервера, inspect — чтение состояния через порты
// рантайма, config — разбор и валидация конфигурации без открытия сети,
// reload — перечитывание конфигурации работающим serve из ExecReload юнита,
// version — версия сборки. Их ровно пять; управления арендаторами из CLI нет
// (architecture.md §6). help и -h — подсказка, а не подкоманда.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"bsetup-push/internal/app"
	"bsetup-push/internal/config"
	"bsetup-push/internal/version"
)

// Коды выхода. Ошибка в командной строке отличается от отказа: первую чинят
// в вызове, второй — в конфигурации или окружении.
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run — тестируемое ядро команды: разбирает подкоманду и возвращает код
// выхода процесса, не трогая глобального состояния.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		return cmdHelp(args[1:], stdout, stderr)
	case "version":
		return cmdVersion(args[1:], stdout, stderr)
	case "config":
		return cmdConfig(args[1:], stdout, stderr)
	case "inspect":
		return cmdInspect(args[1:], stdout, stderr)
	case "serve":
		return cmdServe(args[1:], stdout, stderr)
	case "reload":
		return cmdReload(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "неизвестная подкоманда %q\n", args[0])
		usage(stderr)
		return exitUsage
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `использование: bsetup-pushd <подкоманда> [флаги]

  serve    -config <файл>   запустить сервер
  inspect  -config <файл>   показать состояние: канал, историю, присутствие,
                            живые процессы, арендаторов (только чтение)
  config   -config <файл>   разобрать и провалидировать конфигурацию без запуска
  reload   -config <файл>   проверить конфигурацию и перечитать её работающим
                            serve: команда ExecReload юнита (systemctl reload)
  version                   показать версию сборки

  bsetup-pushd help <подкоманда>   флаги подкоманды

Коды выхода: 0 — успех или подсказка, 1 — отказ (конфигурация, запуск,
чтение состояния), 2 — ошибка в командной строке.
`)
}

// cmdHelp печатает подсказку в stdout: о программе целиком или о флагах
// одной подкоманды. Просьба о подсказке — не ошибка, код выхода нулевой.
func cmdHelp(args []string, stdout, stderr io.Writer) int {
	switch len(args) {
	case 0:
		usage(stdout)
		return exitOK
	case 1:
		fs := subcommandFlags(args[0], stderr)
		if fs == nil {
			fmt.Fprintf(stderr, "help: неизвестная подкоманда %q\n", args[0])
			usage(stderr)
			return exitUsage
		}
		printFlags(fs, stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "help: лишние аргументы: %q\n", args[1:])
		return exitUsage
	}
}

// cmdVersion — NFR-30: версия сборки. Флагов у подкоманды нет, кроме -h.
func cmdVersion(args []string, stdout, stderr io.Writer) int {
	if code, ok := parseFlags(versionFlags(stderr), args, stdout, stderr); !ok {
		return code
	}
	fmt.Fprintln(stdout, version.String())
	return exitOK
}

// loadConfig разбирает флаги подкоманды и конфигурацию. Предупреждения
// валидатора печатаются здесь — они обязаны быть видны и в config, и при
// отказе; при успешном разборе их же получает лог serve.
func loadConfig(fs *flagSet, args []string, stdout, stderr io.Writer) (config.Config, []string, int, bool) {
	if code, ok := parseFlags(fs, args, stdout, stderr); !ok {
		return config.Config{}, nil, code, false
	}
	if *fs.config == "" {
		fmt.Fprintf(stderr, "%s: не задан -config <файл>\n", fs.Name())
		return config.Config{}, nil, exitUsage, false
	}
	cfg, warnings, err := config.Load(*fs.config)
	if err != nil {
		printWarnings(stderr, warnings)
		fmt.Fprintf(stderr, "%s: %v\n", fs.Name(), err)
		return config.Config{}, nil, exitFail, false
	}
	return cfg, warnings, exitOK, true
}

func printWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "предупреждение: %s\n", warning)
	}
}

// cmdServe — то же, что config, плюс запуск: предупреждения уходят в лог
// внутри app.Run, сигналы и graceful shutdown — там же. SIGHUP перечитывает
// тот же файл: окружение — снимок переменных BSPUSH_ на момент старта, а
// свежее приносит подкоманда reload через RUNTIME_DIRECTORY (FR-57). Пару TLS
// перечитывает сам слушатель, своим итогом, и загрузчик перечитывания её не
// проверяет (config.ReloadEnv, FR-63).
//
// SIGHUP перехватывается первым делом, до разбора конфигурации: действие по
// умолчанию у него — завершение, а kill -HUP или docker kill -s HUP может
// прийти, пока процесс ещё читает файлы (systemctl reload до READY=1 юнита
// Type=notify systemd сливает с запуском и сигнала не шлёт). Сигнал ждёт в
// буфере, пока процесс не запустится. После возврата Run сигнал игнорируется,
// а не возвращается к действию по умолчанию: поздний SIGHUP не обрывает выход.
// Окружение процесса уходит в Run целиком: из него Run берёт и NOTIFY_SOCKET.
func cmdServe(args []string, stdout, stderr io.Writer) int {
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	defer signal.Ignore(syscall.SIGHUP)

	fs := serveFlags(stderr)
	cfg, warnings, code, ok := loadConfig(fs, args, stdout, stderr)
	if !ok {
		return code
	}
	file := *fs.config
	reload := app.Reload{
		Load: func(getenv func(string) (string, bool), environ []string) (config.Config, []string, error) {
			return config.ReloadEnv(file, getenv, environ)
		},
		Environ:    os.Environ(),
		RuntimeDir: runtimeDir(),
		Hangups:    hangups,
	}
	if err := app.Run(context.Background(), cfg, warnings, stdout, reload); err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitFail
	}
	return exitOK
}
