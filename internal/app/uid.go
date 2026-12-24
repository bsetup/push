package app

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
)

// Случайный суффикс отличает процесс при повторном использовании PID (ADR-0019).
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
