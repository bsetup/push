package app

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Критерий шага 1: лог в format = "json" даёт валидный JSON на каждую строку.
func TestJSONFormatGivesValidJSONPerLine(t *testing.T) {
	var buf bytes.Buffer
	logger, closeLog, err := newLogger(config.Log{Level: "info", Format: "json"}, &buf)
	require.NoErrorf(t, err, "json-логгер обязан собираться")
	t.Cleanup(func() {
		assert.NoErrorf(t, closeLog(), "закрытие журнала в буфер не должно отказывать")
	})

	logger.Info("первая", slog.String("k", "v"))
	logger.Warn("вторая")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Lenf(t, lines, 2, "две записи обязаны дать две строки, вывод: %q", buf.String())
	for i, line := range lines {
		assert.Truef(t, json.Valid([]byte(line)), "строка %d не является валидным JSON: %q", i, line)
	}
}

func TestTextFormatGivesKeyValueLines(t *testing.T) {
	var buf bytes.Buffer
	logger, closeLog, err := newLogger(config.Log{Level: "info", Format: "text"}, &buf)
	require.NoErrorf(t, err, "text-логгер обязан собираться")
	t.Cleanup(func() {
		assert.NoErrorf(t, closeLog(), "закрытие журнала в буфер не должно отказывать")
	})

	logger.Info("привет")

	assert.Containsf(
		t,
		buf.String(),
		"msg=привет",
		"text-формат обязан давать пары ключ=значение, вывод: %q",
		buf.String(),
	)
	assert.Containsf(t, buf.String(), "level=INFO", "text-формат обязан нести уровень, вывод: %q", buf.String())
}

func TestLevelSilencesRecordsBelowIt(t *testing.T) {
	var buf bytes.Buffer
	logger, closeLog, err := newLogger(config.Log{Level: "warn", Format: "json"}, &buf)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoErrorf(t, closeLog(), "закрытие журнала в буфер не должно отказывать")
	})

	logger.Info("шёпот")
	logger.Warn("крик")

	assert.NotContainsf(t, buf.String(), "шёпот", "запись ниже log.level обязана отфильтровываться")
	assert.Containsf(t, buf.String(), "крик", "запись на уровне log.level обязана проходить")
}

func TestDebugLevelPassesDebugRecords(t *testing.T) {
	var buf bytes.Buffer
	logger, closeLog, err := newLogger(config.Log{Level: "debug", Format: "json"}, &buf)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoErrorf(t, closeLog(), "закрытие журнала в буфер не должно отказывать")
	})

	logger.Debug("подробность")

	assert.Containsf(t, buf.String(), "подробность", "log.level = debug обязан пропускать Debug-записи")
}

// Непустой log.file дублирует поток: stdout остаётся для systemd/докера,
// файл — для logrotate (docs/configuration.md §5).
func TestLogFileDuplicatesStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pushd.log")
	var buf bytes.Buffer
	logger, closeLog, err := newLogger(config.Log{Level: "info", Format: "json", File: path}, &buf)
	require.NoErrorf(t, err, "логгер с файлом обязан собираться")

	logger.Info("в обе стороны")
	require.NoErrorf(t, closeLog(), "закрытие файла лога не должно падать")

	fromFile, err := os.ReadFile(path)
	require.NoErrorf(t, err, "файл лога обязан существовать после записи")
	assert.Containsf(t, string(fromFile), "в обе стороны", "файл обязан получить ту же запись")
	assert.Containsf(t, buf.String(), "в обе стороны", "stdout обязан получить ту же запись")
}

// Неоткрываемый log.file — отказ при старте, а не сервер, молча пишущий
// только в stdout («ни одного молчаливого отказа»).
func TestUnopenableLogFileFailsFast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "нет-такого-каталога", "pushd.log")

	_, _, err := newLogger(config.Log{Level: "info", Format: "json", File: path}, &bytes.Buffer{})

	require.Errorf(t, err, "неоткрываемый log.file обязан давать ошибку")
	assert.Containsf(t, err.Error(), "log.file", "ошибка обязана называть виновный ключ: %v", err)
}
