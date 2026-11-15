package app

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

const (
	inspectKey  = "k"
	inspectPriv = "53579c023fc34a1fe22cb57a74ef5ae7"
	inspectPub  = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
)

// storeConfig — конфигурация с файловым хранилищем: состояние обязано пережить
// процесс, который его записал, иначе читать inspect нечего.
func storeConfig(t *testing.T, dbPath string) config.Config {
	t.Helper()
	return inspectConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = %q
[store]
driver = "sqlite"
dsn = %q
`, inspectKey, dbPath))
}

// seedStore кладёт сообщения в файл SQLite тем же драйвером, которым пишет
// рантайм: чтение обязано проверяться против настоящей записи, а не против
// разложенных в файл байт.
func seedStore(t *testing.T, dbPath, tenantID string, rcpt []channel.Ref, bodies ...string) []protocol.MessageID {
	t.Helper()
	st, err := sqlite.NewStore(t.Context(), dbPath, sqlite.Options{
		MessageTTL: 24 * time.Hour,
		ChannelTTL: 24 * time.Hour,
		Logger:     discardLogger(),
	})
	require.NoErrorf(t, err, "открыть тестовое хранилище")
	defer func() { require.NoErrorf(t, st.Close(), "закрыть тестовое хранилище") }()

	ids := make([]protocol.MessageID, 0, len(bodies))
	for _, body := range bodies {
		id, err := st.Commit(t.Context(), tenantID, []push.Draft{{
			Message: &pb.OutgoingMessage{Body: body, Expiry: 3600, Sender: &pb.Sender{Type: pb.SenderType_BACKEND}},
			Rcpt:    rcpt,
		}})
		require.NoErrorf(t, err, "запись сообщения")
		ids = append(ids, id[0])
	}
	return ids
}

// serverCreated заводит пустую базу хранилища тем же драйвером, что и
// рантайм: inspect базу не создаёт, а только читает (ADR-0041).
func serverCreated(t *testing.T, dbPath string) string {
	t.Helper()
	seedStore(t, dbPath, "default", nil)
	return dbPath
}

func privateRef(t *testing.T, hexID string) []channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "разбор идентификатора канала")
	return []channel.Ref{{Private: id}}
}

// signPair подписывает пару private:public ключом арендатора: без подписи пара
// не разбирается вовсе, и это то же правило, что у запроса (FR-06).
func signPair(priv, pub string) string {
	mac := hmac.New(sha1.New, []byte(inspectKey))
	mac.Write([]byte(priv + ":" + pub))
	return priv + ":" + pub + "." + hex.EncodeToString(mac.Sum(nil))
}

// Сводка канала отвечает на первый вопрос эксплуатанта: есть ли на канале
// подписчики и докуда доехала его история.
func TestInspectShowsChannelPresenceAndLastMessageID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	ids := seedStore(t, dbPath, "default", privateRef(t, inspectPriv), `{"module_id":"pull"}`)
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, Out: &out,
	})

	require.NoErrorf(t, err, "сводка канала обязана собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), inspectPriv, "канал обязан быть назван: %q", out.String())
	assert.Containsf(t, out.String(), "последний mid: "+ids[0].String(),
		"последний mid обязан браться из хранилища: %q", out.String())
	assert.Containsf(t, out.String(), "присутствие: офлайн",
		"без меток присутствия канал обязан показываться офлайн: %q", out.String())
}

// Пустая история — это ответ, а не отсутствие ответа: «сообщения не было» и
// «канал не спрашивали» обязаны различаться в выводе.
func TestInspectShowsEmptyChannelExplicitly(t *testing.T) {
	dbPath := serverCreated(t, filepath.Join(t.TempDir(), "push.db"))
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, Out: &out,
	})

	require.NoErrorf(t, err, "сводка пустого канала обязана собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "последний mid: нет",
		"пустая история обязана называться прямо: %q", out.String())
}

// FR-50: история сообщений — тела и идентификаторы того, что действительно
// лежит в хранилище.
func TestInspectShowsStoredMessages(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	ids := seedStore(t, dbPath, "default", privateRef(t, inspectPriv),
		`{"module_id":"pull","command":"первая"}`, `{"module_id":"pull","command":"вторая"}`)
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, History: true, Out: &out,
	})

	require.NoErrorf(t, err, "история обязана собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "история: 2", "обе записи обязаны быть в выдаче: %q", out.String())
	assert.Containsf(t, out.String(), ids[0].String(), "первый mid: %q", out.String())
	assert.Containsf(t, out.String(), `command\":\"первая`, "тело первого сообщения: %q", out.String())
	assert.Containsf(t, out.String(), `command\":\"вторая`, "тело второго сообщения: %q", out.String())
}

// Курсор работает как у клиента: докачка начинается строго после названного
// mid, само сообщение курсора не повторяется (FR-14).
func TestInspectHistoryStartsStrictlyAfterCursor(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	ids := seedStore(t, dbPath, "default", privateRef(t, inspectPriv), "первое", "второе")
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, History: true, Since: ids[0].String(), Out: &out,
	})

	require.NoErrorf(t, err, "история с курсора обязана собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "история: 1", "после курсора остаётся одно сообщение: %q", out.String())
	assert.Containsf(
		t,
		out.String(),
		"  mid: "+ids[1].String(),
		"сообщение после курсора обязано попасть в выдачу: %q",
		out.String(),
	)
	// Сам курсор в заголовке раздела назван, поэтому проверяется список
	// сообщений, а не весь вывод.
	assert.NotContainsf(t, out.String(), "  mid: "+ids[0].String(), "сообщение курсора не повторяется: %q", out.String())
}

// Курсор, не разбираемый как mid, — отказ: молча взятый нулевой курсор отдал бы
// историю с начала и был бы прочитан как «до курсора ничего нет».
func TestInspectRejectsMalformedCursor(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, History: true, Since: "не-mid", Out: &out,
	})

	require.Errorf(t, err, "неразбираемый курсор обязан отвергаться")
	assert.Containsf(t, err.Error(), "не-mid", "отказ обязан называть виновное значение: %v", err)
}

// CHANNEL_ID разбирается грамматикой клиента: верхний регистр отвергается там
// же и так же, как в запросе (FR-02).
func TestInspectRejectsMalformedChannelID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "push.db")
	var out bytes.Buffer

	err := Inspect(t.Context(), storeConfig(t, dbPath), InspectOptions{
		Tenant: "default", Channel: "53579C023FC34A1FE22CB57A74EF5AE7", Out: &out,
	})

	require.Errorf(t, err, "CHANNEL_ID в верхнем регистре обязан отвергаться (FR-02)")
	assert.Containsf(t, err.Error(), "CHANNEL_ID", "отказ обязан называть параметр: %v", err)
}

// FR-50: inspect читает состояние, но сервером не становится — адреса из
// [[listener]] и observability.address он не занимает, иначе диагностику
// нельзя было бы запустить на машине с работающим процессом.
func TestInspectOpensNoListeners(t *testing.T) {
	dbPath := serverCreated(t, filepath.Join(t.TempDir(), "push.db"))
	cfg := inspectConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = %q
[store]
driver = "sqlite"
dsn = %q
[[listener]]
address = %q
routes = ["sub"]
[observability]
address = %q
`, inspectKey, dbPath, holdAddress(t), holdAddress(t)))
	var out bytes.Buffer

	err := Inspect(t.Context(), cfg, InspectOptions{Tenant: "default", Channel: inspectPriv, Out: &out})

	require.NoErrorf(t, err, "занятые адреса слушателей не должны мешать чтению состояния, вывод: %q", out.String())
}

// holdAddress занимает адрес на время теста и возвращает его: проверяемое
// поведение — «inspect этот адрес не трогает», и доказывает его занятость.
func holdAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "занять адрес для проверки")
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// presenceConfig — общий реестр присутствия без сети: тот же sqldb, но на
// файле SQLite, поэтому метку видит и процесс теста, и inspect.
func presenceConfig(t *testing.T, dbPath, presencePath string) config.Config {
	t.Helper()
	return inspectConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = %q
[store]
driver = "sqlite"
dsn = %q
[presence]
driver = "sql"
dsn = %q
`, inspectKey, dbPath, presencePath))
}

func openPresence(t *testing.T, presencePath string) *sqldb.Presence {
	t.Helper()
	pr, err := sqldb.NewPresence(t.Context(), sqldb.PresenceOptions{
		DSN:         presencePath,
		OnlineTTL:   120 * time.Second,
		OnlineDelta: 10 * time.Second,
		Logger:      discardLogger(),
	})
	require.NoErrorf(t, err, "открыть тестовый реестр присутствия")
	t.Cleanup(func() {
		require.NoErrorf(t, pr.Close(), "закрыть тестовый реестр присутствия")
	})
	return pr
}

// Обе части канала — два ключа одной метки (ADR-0009), и подробный разбор
// присутствия обязан называть каждую: расхождение между ними и есть то, ради
// чего смотрят -presence.
func TestInspectShowsPresenceOfEachChannelPart(t *testing.T) {
	dir := t.TempDir()
	dbPath, presencePath := serverCreated(t, filepath.Join(dir, "push.db")), filepath.Join(dir, "presence.db")
	priv, err := channel.ParseID(inspectPriv)
	require.NoErrorf(t, err, "разбор приватного канала")
	pub, err := channel.ParseID(inspectPub)
	require.NoErrorf(t, err, "разбор публичного канала")
	require.NoErrorf(t, openPresence(t, presencePath).Touch(t.Context(), "default",
		[]channel.Ref{{Private: priv, Public: pub, HasPublic: true}}), "поставить метку присутствия")
	var out bytes.Buffer

	err = Inspect(t.Context(), presenceConfig(t, dbPath, presencePath), InspectOptions{
		Tenant: "default", Channel: signPair(inspectPriv, inspectPub), Presence: true, Out: &out,
	})

	require.NoErrorf(t, err, "присутствие обязано собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "приватная часть "+inspectPriv+": онлайн",
		"метка приватной части: %q", out.String())
	assert.Containsf(t, out.String(), "публичная часть "+inspectPub+": онлайн",
		"метка публичной части: %q", out.String())
}

// Сводка канала спрашивает присутствие по-настоящему: «офлайн» в ней обязано
// означать отсутствие метки, а не отсутствие вопроса.
func TestInspectSummaryShowsOnlineChannel(t *testing.T) {
	dir := t.TempDir()
	dbPath, presencePath := serverCreated(t, filepath.Join(dir, "push.db")), filepath.Join(dir, "presence.db")
	require.NoErrorf(t, openPresence(t, presencePath).Touch(t.Context(), "default",
		privateRef(t, inspectPriv)), "поставить метку присутствия")
	var out bytes.Buffer

	err := Inspect(t.Context(), presenceConfig(t, dbPath, presencePath), InspectOptions{
		Tenant: "default", Channel: inspectPriv, Out: &out,
	})

	require.NoErrorf(t, err, "сводка канала обязана собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "присутствие: онлайн",
		"канал с меткой обязан показываться онлайн: %q", out.String())
}

// Порядок процессов задаётся uid, а не драйвером: у реестра в памяти он идёт
// от обхода карты, и два запуска подряд иначе не сравнить между собой.
func TestInspectSortsProcessesByUID(t *testing.T) {
	dir := t.TempDir()
	dbPath, presencePath := serverCreated(t, filepath.Join(dir, "push.db")), filepath.Join(dir, "presence.db")
	pr := openPresence(t, presencePath)
	for _, uid := range []string{"я-узел", "а-узел"} {
		require.NoErrorf(t, pr.PublishStats(t.Context(), push.ProcessStats{UID: uid, At: time.Now()}),
			"опубликовать запись процесса %q", uid)
	}
	var out bytes.Buffer

	err := Inspect(t.Context(), presenceConfig(t, dbPath, presencePath), InspectOptions{
		Processes: true, Out: &out,
	})

	require.NoErrorf(t, err, "список процессов обязан собираться, вывод: %q", out.String())
	first := strings.Index(out.String(), "uid: а-узел")
	second := strings.Index(out.String(), "uid: я-узел")
	require.NotEqualf(t, -1, first, "первый процесс обязан быть в выдаче: %q", out.String())
	require.NotEqualf(t, -1, second, "второй процесс обязан быть в выдаче: %q", out.String())
	assert.Lessf(t, first, second, "процессы обязаны идти по порядку uid: %q", out.String())
}

// FR-50: список живых процессов — реестр процессов, прочитанный с локальной
// машины, без похода через nginx.
func TestInspectShowsLiveProcesses(t *testing.T) {
	dir := t.TempDir()
	dbPath, presencePath := serverCreated(t, filepath.Join(dir, "push.db")), filepath.Join(dir, "presence.db")
	require.NoErrorf(t, openPresence(t, presencePath).PublishStats(t.Context(), push.ProcessStats{
		UID: "узел-1-42-ab", PID: 42, At: time.Now(), Version: "тест", Channels: 3, Websockets: 2, Pollings: 1,
	}), "опубликовать запись процесса")
	var out bytes.Buffer

	err := Inspect(t.Context(), presenceConfig(t, dbPath, presencePath), InspectOptions{
		Processes: true, Out: &out,
	})

	require.NoErrorf(t, err, "список процессов обязан собираться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "процессы: 1", "живой процесс ровно один: %q", out.String())
	assert.Containsf(t, out.String(), "узел-1-42-ab", "uid процесса: %q", out.String())
	assert.Containsf(t, out.String(), "версия: тест", "версия сборки процесса (NFR-30): %q", out.String())
	assert.Containsf(t, out.String(), "websockets: 2", "счётчики процесса: %q", out.String())
}

// FR-50: inspect не изменяет данные. Собственной записи в реестр присутствия он
// не публикует — иначе диагностика добавляла бы в реестр живой процесс,
// которого нет.
func TestInspectDoesNotRegisterItselfAmongProcesses(t *testing.T) {
	dir := t.TempDir()
	dbPath, presencePath := serverCreated(t, filepath.Join(dir, "push.db")), filepath.Join(dir, "presence.db")
	openPresence(t, presencePath) // реестр заводится, но пуст
	var out bytes.Buffer

	err := Inspect(t.Context(), presenceConfig(t, dbPath, presencePath), InspectOptions{
		Processes: true, Out: &out,
	})

	require.NoErrorf(t, err, "список процессов обязан собираться и пустым, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "процессы: 0",
		"inspect не должен считать процессом себя: %q", out.String())
}
