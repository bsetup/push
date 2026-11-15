package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"

	"bsetup-push/internal/app"
)

// cmdReload — FR-57: команда ExecReload юнита, то есть systemctl reload.
// Окружение работающего serve снаружи не меняется, а systemd запускает
// ExecReload со свежим: заново прочитанным EnvironmentFile, после
// daemon-reload — и с Environment= дроп-инов. Поэтому подкоманда:
//
//  1. проверяет весь набор файлов со своим окружением, как config; отказ —
//     ненулевой код без сигнала: systemctl reload показывает ошибку, а
//     процесс работает с прежней конфигурацией;
//  2. оставляет снимок своих переменных BSPUSH_ в
//     $RUNTIME_DIRECTORY/reload.json;
//  3. шлёт SIGHUP процессу $MAINPID — сама, без /bin/kill и оболочки.
//
// Итог перечитывания пишет в журнал уже serve: подкоманда возвращается
// раньше, чем процесс применит набор.
func cmdReload(args []string, stdout, stderr io.Writer) int {
	return reloadWith(args, stdout, stderr, syscall.Kill)
}

// reloadWith — cmdReload с сигналом kill: тест подставляет шпиона, чтобы
// проверить, что отказ сигнала не посылает.
func reloadWith(args []string, stdout, stderr io.Writer, kill func(pid int, sig syscall.Signal) error) int {
	_, warnings, code, ok := loadConfig(reloadFlags(stderr), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	// Каталог и процесс проверяются до записи: снимок, оставленный без
	// сигнала, подхватил бы следующий SIGHUP, посланный не этой командой.
	dir := runtimeDir()
	pid, err := mainPID()
	if err == nil && dir == "" {
		err = errors.New("нет RUNTIME_DIRECTORY — каталога RuntimeDirectory= юнита")
	}
	if err != nil {
		fmt.Fprintf(stderr, "reload: запускается из ExecReload юнита systemd (systemctl reload bsetup-pushd): %v\n", err)
		return exitFail
	}
	if err := app.HandOff(dir, os.Environ(), func() error { return kill(pid, syscall.SIGHUP) }); err != nil {
		fmt.Fprintf(stderr, "reload: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(stdout, "конфигурация корректна: процессу %d отправлен SIGHUP, итог — в журнале сервиса\n", pid)
	return exitOK
}

// mainPID — номер процесса serve из MAINPID, который systemd задаёт командам
// ExecReload. Ноль и отрицательный номер kill понимает как группу процессов, и
// они отвергаются наравне с пустым.
func mainPID() (int, error) {
	value := os.Getenv("MAINPID")
	if value == "" {
		return 0, errors.New("нет MAINPID — номера процесса serve")
	}
	pid, err := strconv.Atoi(value)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("MAINPID = %q — не номер процесса", value)
	}
	return pid, nil
}

// runtimeDir — каталог передачи окружения: RUNTIME_DIRECTORY юнита. Каталогов
// RuntimeDirectory= в юните может быть несколько — systemd перечисляет их через
// «:», — и передача идёт через первый; serve и reload читают одну переменную и
// выбирают одинаково.
func runtimeDir() string {
	dir, _, _ := strings.Cut(os.Getenv("RUNTIME_DIRECTORY"), ":")
	return dir
}
