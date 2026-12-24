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

func cmdReload(args []string, stdout, stderr io.Writer) int {
	return reloadWith(args, stdout, stderr, syscall.Kill)
}

func reloadWith(args []string, stdout, stderr io.Writer, kill func(pid int, sig syscall.Signal) error) int {
	_, warnings, code, ok := loadConfig(reloadFlags(stderr), args, stdout, stderr)
	if !ok {
		return code
	}
	printWarnings(stderr, warnings)

	// Без сигнала оставшийся снимок подхватил бы следующий SIGHUP.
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

// kill трактует неположительный PID как группу процессов.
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

// systemd разделяет несколько RuntimeDirectory двоеточием.
func runtimeDir() string {
	dir, _, _ := strings.Cut(os.Getenv("RUNTIME_DIRECTORY"), ":")
	return dir
}
