package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

const (
	cliKey  = "тестовый-ключ"
	cliPriv = "53579c023fc34a1fe22cb57a74ef5ae7"
)

// seedSQLite кладёт в файл хранилища одинаковые для всех драйверов входные
// данные: критерий шага требует сравнивать ответ на одном и том же состоянии.
func seedSQLite(t *testing.T, dbPath string, bodies ...string) {
	t.Helper()
	st, err := sqlite.NewStore(t.Context(), dbPath, sqlite.Options{
		MessageTTL: 24 * time.Hour,
		ChannelTTL: 24 * time.Hour,
	})
	require.NoErrorf(t, err, "открыть тестовое хранилище")
	defer func() { require.NoErrorf(t, st.Close(), "закрыть тестовое хранилище") }()

	priv, err := channel.ParseID(cliPriv)
	require.NoErrorf(t, err, "разбор канала")
	rcpt := []channel.Ref{{Private: priv}}

	for _, body := range bodies {
		_, err := st.Commit(t.Context(), "default", []push.Draft{{
			Message: &pb.OutgoingMessage{Body: body, Expiry: 3600, Sender: &pb.Sender{Type: pb.SenderType_BACKEND}},
			Rcpt:    rcpt,
		}})
		require.NoErrorf(t, err, "запись сообщения")
	}
}

// FR-50: inspect показывает содержимое канала и историю по конфигурации
// установки, без запуска сервера.
func TestInspectShowsChannelAndHistory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	seedSQLite(t, dbPath, `{"module_id":"pull","command":"тест"}`)
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[security]
key = %q
[store]
driver = "sqlite"
dsn = %q
[observability]
address = "127.0.0.1:0"
`, cliKey, dbPath))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-tenant", "default", "-channel", cliPriv, "-history"}, &out, &errOut)

	require.Zerof(t, code, "inspect обязан завершаться нулём, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "канал 1: приватный "+cliPriv, "сводка канала: %q", out.String())
	assert.Containsf(t, out.String(), `command\":\"тест`, "тело сообщения из истории: %q", out.String())
}

// Критерий шага 14: на конфигурациях с разными драйверами один и тот же вопрос
// об одном и том же состоянии даёт один и тот же ответ (FR-50). Здесь сравнение
// идёт без сети — драйвер присутствия сменён с memory на sql поверх файла
// SQLite; редис и СУБД сравниваются тем же способом за тегом backends.
func TestInspectAnswersIdenticallyOnDifferentDrivers(t *testing.T) {
	body := `{"module_id":"pull","command":"одно и то же"}`
	memoryOut := inspectOn(t, `driver = "memory"`, "", body)
	sqlOut := inspectOn(t, `driver = "sql"`, filepath.Join(t.TempDir(), "presence.db"), body)

	require.Equalf(t, normalize(memoryOut), normalize(sqlOut),
		"ответ обязан не зависеть от драйвера:\n%s\n---\n%s", memoryOut, sqlOut)
	assert.Containsf(t, memoryOut, "история: 1", "сравниваться обязан непустой ответ: %q", memoryOut)
}

// Критерий шага 14 называет среди драйверов и memory. Наполнить его снаружи
// нельзя — состояние живёт в памяти того процесса, который его записал, —
// поэтому сравнение идёт на пустом канале: вопрос тот же, и ответ обязан
// совпасть дословно, вплоть до формулировки «последний mid: нет».
func TestInspectAnswersIdenticallyOnMemoryAndFileStore(t *testing.T) {
	memoryOut := inspectStore(t, `driver = "memory"`, "")
	// Базу заводит сервер: inspect только читает (ADR-0041).
	dbPath := filepath.Join(t.TempDir(), "push.db")
	seedSQLite(t, dbPath)
	sqliteOut := inspectStore(t, `driver = "sqlite"`, dbPath)

	require.Equalf(t, memoryOut, sqliteOut,
		"ответ на пустом канале обязан не зависеть от драйвера хранилища:\n%s\n---\n%s", memoryOut, sqliteOut)
	assert.Containsf(t, memoryOut, "последний mid: нет", "сравниваться обязан осмысленный ответ: %q", memoryOut)
}

// inspectStore прогоняет вопрос о пустом канале на конфигурации с названным
// драйвером хранилища и возвращает вывод.
func inspectStore(t *testing.T, storeDriver, storeDSN string) string {
	t.Helper()
	dsn := ""
	if storeDSN != "" {
		dsn = fmt.Sprintf("dsn = %q", storeDSN)
	}
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[security]
key = %q
[store]
%s
%s
[observability]
address = "127.0.0.1:0"
`, cliKey, storeDriver, dsn))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-tenant", "default", "-channel", cliPriv,
		"-history", "-presence", "-processes"}, &out, &errOut)

	require.Zerof(t, code, "inspect на хранилище %s обязан завершаться нулём, stderr: %q", storeDriver, errOut.String())
	return out.String()
}

// inspectOn прогоняет один и тот же вопрос на конфигурации с названным
// драйвером присутствия и возвращает вывод.
func inspectOn(t *testing.T, presenceDriver, presenceDSN, body string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "push.db")
	seedSQLite(t, dbPath, body)

	dsn := ""
	if presenceDSN != "" {
		dsn = fmt.Sprintf("dsn = %q", presenceDSN)
		// Реестр присутствия на файле заводит сервер: inspect только читает
		// (ADR-0041).
		pr, err := sqldb.NewPresence(t.Context(), sqldb.PresenceOptions{DSN: presenceDSN})
		require.NoErrorf(t, err, "завести реестр присутствия")
		require.NoErrorf(t, pr.Close(), "закрыть реестр присутствия")
	}
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[security]
key = %q
[store]
driver = "sqlite"
dsn = %q
[presence]
%s
%s
[observability]
address = "127.0.0.1:0"
`, cliKey, dbPath, presenceDriver, dsn))
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path, "-tenant", "default", "-channel", cliPriv,
		"-history", "-presence", "-processes", "-tenants"}, &out, &errOut)

	require.Zerof(t, code, "inspect на драйвере %s обязан завершаться нулём, stderr: %q", presenceDriver, errOut.String())
	return out.String()
}

// normalize убирает из вывода то, что задают часы: mid несёт время выдачи, а
// время создания печатается рядом. Всё остальное обязано совпадать дословно.
func normalize(out string) string {
	out = regexp.MustCompile(`\d{26}`).ReplaceAllString(out, "<mid>")
	return regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`).ReplaceAllString(out, "<время>")
}

// Пустая командная строка inspect — это опечатка, а не запрос пустого отчёта.
func TestInspectWithoutTargetFails(t *testing.T) {
	path := writeConfig(t, `
[security]
key = "k"
[store]
driver = "memory"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-config", path}, &out, &errOut)

	require.NotZerof(t, code, "inspect без вопроса обязан отказывать, stdout: %q", out.String())
	assert.Containsf(t, errOut.String(), "-channel", "отказ обязан подсказывать флаги: %q", errOut.String())
}

func TestInspectWithoutConfigFlagFails(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"inspect", "-processes"}, &out, &errOut)

	require.NotZerof(t, code, "inspect без -config обязан отказывать")
	assert.Containsf(t, errOut.String(), "-config", "отказ обязан называть недостающий флаг: %q", errOut.String())
}

// Подкоманд ровно четыре, и подсказка обязана называть все: неназванной
// подкомандой не пользуются (docs/architecture.md §6).
func TestUsageListsAllFourSubcommands(t *testing.T) {
	var out, errOut bytes.Buffer

	run(nil, &out, &errOut)

	for _, name := range []string{"serve", "inspect", "config", "version"} {
		assert.Containsf(t, errOut.String(), name, "подсказка обязана называть подкоманду %q: %q", name, errOut.String())
	}
}

// FR-50: управления арендаторами из CLI нет — inspect только показывает.
func TestNoTenantMutationSubcommands(t *testing.T) {
	for _, name := range []string{"tenant-add", "tenant-set", "tenant-remove", "tenant"} {
		var out, errOut bytes.Buffer

		code := run([]string{name}, &out, &errOut)

		require.NotZerof(t, code, "подкоманды %q не должно существовать", name)
	}
}

// Критерий шага 22: inspect на несуществующем пути к базе — ненулевой код и ни
// одного созданного файла или каталога (П8-05). Конфигурации — враждебные
// ins.toml и ins2.toml аудита с путём, перенесённым во временный каталог.
func TestInspectOnMissingDatabaseFailsAndCreatesNothing(t *testing.T) {
	for _, name := range []string{"ins.toml", "ins2.toml"} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join("..", "..", "internal", "config", "testdata", "hostile", name))
			require.NoErrorf(t, err, "враждебная конфигурация %s", name)
			work := t.TempDir()
			dsn := regexp.MustCompile(`dsn="([^"]+)"`).FindSubmatch(src)
			require.NotNilf(t, dsn, "в %s обязан быть store.dsn", name)
			cfg := strings.Replace(string(src), string(dsn[1]), filepath.Join(work, string(dsn[1])), 1)
			path := writeConfig(t, cfg)
			var out, errOut bytes.Buffer

			code := run(
				[]string{"inspect", "-config", path, "-tenant", "default", "-channel", cliPriv, "-history"},
				&out,
				&errOut,
			)

			require.NotZerof(t, code, "inspect без базы обязан отказывать, stdout: %q", out.String())
			assert.Containsf(t, errOut.String(), "не создаёт", "отказ обязан объяснять, почему базы нет: %q", errOut.String())
			entries, err := os.ReadDir(work)
			require.NoError(t, err)
			assert.Emptyf(t, entries, "inspect не создаёт ни файла, ни каталога: %v", entries)
		})
	}
}
