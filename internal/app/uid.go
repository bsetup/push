package app

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
)

// newProcessUID собирает уникальный идентификатор процесса вида
// <hostname>-<pid>[-<instance_suffix>]-<4 случайных байта в hex>.
//
// Основа идентификатора — хост и pid, уже различающие процессы. Случайный
// суффикс разбирает единственный оставшийся вырожденный случай,
// переиспользование pid после быстрого рестарта, и потому генерируется всегда:
// instance_suffix лишь добавляет читаемую метку и суффикс не заменяет
// (ADR-0019, site/content/docs/configuration/params.md). Значение вычисляется один раз на
// старте; шина отбрасывает по нему собственные публикации, реестр процессов
// различает процессы.
func newProcessUID(instanceSuffix string) (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("hostname для uid процесса: %w", err)
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("случайный суффикс uid процесса: %w", err)
	}
	suffix := hex.EncodeToString(raw[:])
	if instanceSuffix != "" {
		suffix = instanceSuffix + "-" + suffix
	}
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), suffix), nil
}
