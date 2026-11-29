//go:build backends

package sqlha

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Разрушающая часть TestPostgresHAFailover: фенсинг primary, promotion
// standby и восстановление прежних SQL-пулов и живого процесса serve без их
// пересоздания (NFR-39, ADR-0083). Проверка доказывает работу после
// переключения, а не нулевой RPO у публикаций с неизвестным исходом в самом
// окне переключения.

const (
	// Живой процесс serve: один арендатор default из таблицы, канал
	// aa…01. Ключ k и способ защиты network заданы заданием шага 4.
	liveTenant  = "default"
	liveKey     = "k"
	liveChannel = "aa000000000000000000000000000001"

	// Арендатор, добавляемый на новом writer после promotion и видимый
	// после штатного SIGHUP: доказательство перечитывания источника без
	// перезапуска процесса.
	reloadedTenant  = "ha-reloaded"
	reloadedKey     = "k2"
	reloadedChannel = "aa000000000000000000000000000002"

	// testTenant — арендатор собственных объектов теста: Store, Presence и
	// базы арендаторов, которые не переоткрываются после переключения.
	testTenant  = "portal-failover"
	testKey     = "k-portal-failover"
	testChannel = "aa000000000000000000000000000011"

	// serveBin — путь собранного бинаря относительно корня репозитория;
	// его собирает run.sh целью make build перед тестом.
	serveBin = "bin/bsetup-pushd"

	// opTimeout — срок одной операции на период переключения: каждый вызов
	// ограничен 1 с, а восстановление пулов проверяется не дольше 10 с.
	opTimeout = time.Second
)

// exerciseFailover — фаза переключения: начиная с прогрева собственных пулов
// и заканчивая доставкой после promotion на прежнюю WS-сессию.
func exerciseFailover(t *testing.T, st stand) {
	t.Helper()

	primaryEP := endpointOf(st.primary)
	standbyEP := endpointOf(st.standby)
	require.NotNilf(t, st.primary.User, "адрес primary обязан нести учётные данные стенда")
	user := st.primary.User.Username()
	password, ok := st.primary.User.Password()
	require.Truef(t, ok, "адрес primary обязан нести пароль стенда")
	database := strings.TrimPrefix(st.primary.Path, "/")

	logger := slog.New(slog.DiscardHandler)

	// До отказа стенд обязан быть синхронной репликой, а не случайным
	// async-прогоном: иначе сохранность подтверждённых сообщений ничем не
	// гарантирована, и проверка «история без потерь» ничего не доказывала бы.
	require.Equalf(t, "sync", queryScalar(t, st.primary.String(),
		"SELECT sync_state FROM pg_stat_replication WHERE application_name = 'standby'"),
		"стенд обязан быть синхронным до переключения")

	// Собственные объекты теста — Store, Presence и база арендаторов — живут
	// в отдельной схеме и не переоткрываются после переключения. DSN
	// многоадресный: standby первым, target_session_attrs=read-write.
	testSchema := spaceName()
	failoverSchema(t, st.primary.String(), st.standby.String(), testSchema)
	testDSN := multiHostURL(user, password, database, testSchema, standbyEP, primaryEP)

	store, err := sqldb.NewStore(t.Context(), sqldb.StoreOptions{
		Driver:     sqldb.DriverPostgres,
		DSN:        testDSN,
		MessageTTL: time.Hour,
		ChannelTTL: time.Hour,
		OpTimeout:  opTimeout,
		Logger:     logger,
	})
	require.NoErrorf(t, err, "хранилище теста обязано собираться по многоадресному DSN")
	t.Cleanup(func() { _ = store.Close() })

	presence, err := sqldb.NewPresence(t.Context(), sqldb.PresenceOptions{
		DSN:         testDSN,
		OnlineTTL:   time.Minute,
		OnlineDelta: time.Second,
		OpTimeout:   opTimeout,
		Logger:      logger,
	})
	require.NoErrorf(t, err, "присутствие теста обязано собираться по многоадресному DSN")
	t.Cleanup(func() { _ = presence.Close() })

	tenantDB, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, testDSN, sqldb.Pool{OpTimeout: opTimeout})
	require.NoErrorf(t, err, "база арендаторов теста обязана открываться по многоадресному DSN")
	t.Cleanup(func() { _ = tenantDB.Close() })
	require.NoErrorf(t, sqldb.EnsureTenantSchema(t.Context(), tenantDB),
		"таблица арендаторов теста обязана заводиться")
	_, err = tenantDB.ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')`, testTenant, testKey)
	require.NoErrorf(t, err, "строка арендатора теста обязана вставляться")
	registry := tenant.NewRegistry(tenant.Default{Algo: "sha1", Logger: logger},
		tenant.NewSQLSource(tenantDB.DB, config.Limits{}, logger))
	require.NoErrorf(t, registry.Reload(t.Context()), "реестр теста обязан загрузить арендатора до переключения")

	// Прогрев и сохранение состояния: mid и история, строка арендатора,
	// метка присутствия и запись процесса.
	ref := mustChannel(t, testChannel)
	const beforeBody = "до переключения"
	beforeIDs, err := store.Commit(t.Context(), testTenant, []push.Draft{{
		Message: &pb.OutgoingMessage{Body: beforeBody, Expiry: 3600},
		Rcpt:    []channel.Ref{ref},
	}})
	require.NoErrorf(t, err, "партия до переключения обязана фиксироваться")
	require.Lenf(t, beforeIDs, 1, "партия до переключения — один mid")
	require.Falsef(t, beforeIDs[0].IsZero(), "mid до переключения не нулевой")
	beforeMid := beforeIDs[0]

	require.NoErrorf(t, presence.Touch(t.Context(), testTenant, []channel.Ref{ref}),
		"метка присутствия обязана ставиться до переключения")
	online, err := presence.Online(t.Context(), testTenant, []channel.Ref{ref})
	require.NoErrorf(t, err, "присутствие обязано отвечать до переключения")
	require.Equalf(t, []bool{true}, online, "канал обязан быть онлайн до переключения")
	const testProcUID = "sqlha-failover-test"
	require.NoErrorf(t, presence.PublishStats(t.Context(), push.ProcessStats{
		UID: testProcUID, PID: 12345, Version: "sql-ha",
	}), "запись процесса обязана публиковаться до переключения")

	// Живой процесс serve на собственной схеме: один арендатор default уже
	// в таблице, локальная шина убирает Redis из проверки отказа SQL.
	serveSchema := spaceName()
	failoverSchema(t, st.primary.String(), st.standby.String(), serveSchema)
	prepareTenantRow(t, st.primary, user, password, database, serveSchema, liveTenant, liveKey)

	serveDSN := multiHostURL(user, password, database, serveSchema, standbyEP, primaryEP)
	proc, subAddr, serviceAddr := startLiveServe(t, serveDSN)

	// Подписка WebSocket и первая публикация; доказательство доставки — кадр
	// с телом и корректным mid, а не HTTP 200 издателя.
	conn := dialSubscribe(t, subAddr, liveChannel, liveKey)
	// Подписка без курсора не докачивает: публикация раньше регистрации в
	// реестре пропала бы. Ждём счётчик соединений, чтобы не гоняться с 101.
	waitWebSocketSubscribed(t, serviceAddr)
	publishText(t, subAddr, "/bitrix/pub/", liveChannel, liveKey, "before-failover")
	frame := readFrame(t, conn, 10*time.Second)
	require.Lenf(t, frame, 1, "кадр обязан нести ровно одно сообщение")
	require.Equalf(t, "before-failover", frame[0].body, "кадр обязан нести опубликованное тело")
	require.Falsef(t, frame[0].mid.IsZero(), "кадр обязан нести корректный mid")

	// Докачка того же сообщения с нулевого курсора.
	caught := longPoll(t, subAddr, "/bitrix/sub/", liveChannel, liveKey, protocol.MessageID{}.String())
	require.Lenf(t, caught, 1, "докачка обязана вернуть ровно одно сообщение")
	require.Equalf(t, frame[0].mid, caught[0].mid, "докачка обязана вернуть тот же mid")
	require.Equalf(t, "before-failover", caught[0].body, "докачка обязана вернуть то же тело")

	// Фенсинг старого primary: SIGKILL, затем подтверждение остановки.
	fencePrimary(t, st)

	// Окно без writer: операция старого Store отказывает, /readyz — 503,
	// /healthz — 200, процесс жив. Сохранённая подписка не пересоздаётся.
	_, err = store.Commit(t.Context(), testTenant, []push.Draft{{
		Message: &pb.OutgoingMessage{Body: "не должен записаться", Expiry: 3600},
		Rcpt:    []channel.Ref{ref},
	}})
	require.Errorf(t, err, "операция старого Store обязана отказывать без writer, а не давать ложный успех")
	require.Equalf(t, http.StatusServiceUnavailable, httpStatus(t, "http://"+serviceAddr+"/readyz"),
		"/readyz обязан отвечать 503 при остановленном primary")
	require.Equalf(t, http.StatusOK, httpStatus(t, "http://"+serviceAddr+"/healthz"),
		"/healthz обязан оставаться 200 при остановленном primary")
	require.Truef(t, proc.running(), "serve обязан пережить остановку primary")

	// Promotion standby и сброс синхронного ожидания на новом primary.
	promoteStandby(t, st)
	resetSyncOn(t, st.standby.String())

	// Без переоткрытия Store/Presence/tenant DB — успешные операции на новом
	// primary в течение 10 с.
	const afterBody = "после переключения"
	var afterMid protocol.MessageID
	require.Eventuallyf(t, func() bool {
		ids, err := store.Commit(t.Context(), testTenant, []push.Draft{{
			Message: &pb.OutgoingMessage{Body: afterBody, Expiry: 3600},
			Rcpt:    []channel.Ref{ref},
		}})
		if err != nil || len(ids) != 1 || ids[0].IsZero() {
			return false
		}
		afterMid = ids[0]
		return afterMid.Compare(beforeMid) > 0
	}, 10*time.Second, 200*time.Millisecond, "Store обязан восстановиться на новом writer со строго большим mid")

	bodies, mids := historyOf(t.Context(), t, store, testTenant, ref)
	require.Equalf(t, []string{beforeBody, afterBody}, bodies,
		"история обязана сохранить прежнее сообщение и нести ровно одно новое, без потерь и дублей")
	require.Equalf(t, []protocol.MessageID{beforeMid, afterMid}, mids,
		"mid истории обязаны идти по возрастанию")

	// Сначала читается реплицированное состояние, до любой записи: метка
	// присутствия и запись процесса обязаны пережить promotion без пересоздания,
	// иначе регрессия потери состояния прошла бы мимо проверки, которая сама
	// пересоздаёт их Touch и PublishStats.
	require.Eventuallyf(t, func() bool {
		online, err := presence.Online(t.Context(), testTenant, []channel.Ref{ref})
		if err != nil || len(online) != 1 || !online[0] {
			return false
		}
		procs, err := presence.Processes(t.Context())
		if err != nil {
			return false
		}
		for _, p := range procs {
			if p.UID == testProcUID {
				return true
			}
		}
		return false
	}, 10*time.Second, 200*time.Millisecond,
		"Presence обязан читать реплицированные метку и запись процесса на новом writer")

	// Запись на новом writer: Touch продлевает метку, PublishStats публикует
	// запись процесса заново.
	require.NoErrorf(t, presence.Touch(t.Context(), testTenant, []channel.Ref{ref}),
		"метка присутствия обязана ставиться на новом writer")
	require.NoErrorf(t, presence.PublishStats(t.Context(), push.ProcessStats{
		UID: testProcUID, PID: 12345, Version: "sql-ha",
	}), "запись процесса обязана публиковаться на новом writer")

	// Новый арендатор на новом writer и успешный Registry.Reload без
	// переоткрытия базы арендаторов.
	const reloadedTestTenant = "portal-failover-new"
	require.Eventuallyf(t, func() bool {
		_, err := tenantDB.ExecContext(t.Context(),
			`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')
			 ON CONFLICT (id) DO NOTHING`, reloadedTestTenant, testKey)
		if err != nil {
			return false
		}
		return registry.Reload(t.Context()) == nil
	}, 10*time.Second, 200*time.Millisecond, "реестр обязан перезагрузиться с новым арендатором на новом writer")
	require.Lenf(t, registry.All(), 2, "реестр обязан видеть обоих арендаторов")

	// Прежний PID и та же WS-сессия: /readyz возвращается к 200, публикация
	// after-failover приходит кадром на прежнюю подписку.
	require.Eventuallyf(t, func() bool {
		code, err := tryStatus("http://" + serviceAddr + "/readyz")
		return err == nil && code == http.StatusOK
	}, 10*time.Second, 200*time.Millisecond, "/readyz обязан вернуться к 200 после promotion")
	require.Truef(t, proc.running(), "PID serve обязан не измениться после promotion")

	publishText(t, subAddr, "/bitrix/pub/", liveChannel, liveKey, "after-failover")
	afterFrame := readFrame(t, conn, 10*time.Second)
	require.Lenf(t, afterFrame, 1, "кадр обязан нести ровно одно сообщение")
	require.Equalf(t, "after-failover", afterFrame[0].body, "прежняя WS-сессия обязана получить новое тело")
	require.Positivef(t, afterFrame[0].mid.Compare(frame[0].mid),
		"mid after-failover обязан быть больше before-failover")

	// Переподключение long-polling с курсором before-failover возвращает
	// after-failover ровно один раз.
	recaught := longPoll(t, subAddr, "/bitrix/sub/", liveChannel, liveKey, frame[0].mid.String())
	require.Lenf(t, recaught, 1, "докачка с курсором before-failover обязана вернуть ровно одно сообщение")
	require.Equalf(t, "after-failover", recaught[0].body, "докачка обязана вернуть новое тело")
	require.Equalf(t, afterFrame[0].mid, recaught[0].mid, "докачка обязана вернуть mid after-failover")

	// Источник арендаторов обновляется штатным SIGHUP после изменения строки
	// на новом primary, без перезапуска: публикация и докачка через префикс
	// /ha-reloaded/ с ключом k2 — доказательство, а не HTTP 200.
	insertReloadedTenant(t, st.standby, user, password, database, serveSchema)
	reloadTenantsViaSighup(t, proc)

	publishText(t, subAddr, "/ha-reloaded/bitrix/pub/", reloadedChannel, reloadedKey, "reload-visible")
	reloaded := longPoll(t, subAddr, "/ha-reloaded/bitrix/sub/", reloadedChannel, reloadedKey,
		protocol.MessageID{}.String())
	require.Lenf(t, reloaded, 1, "публикация нового арендатора обязана докачиваться")
	require.Equalf(t, "reload-visible", reloaded[0].body, "новый арендатор обязан доставить тело")
}

// serveConfig — конфигурация живого процесса: single с внешними SQL и
// локальной шиной, три многоадресных DSN на одну схему, сроки операций 1 с.
func serveConfig(dsn string) string {
	return `[server]
mode = "single"
shutdown_delay = "1s"
shutdown_timeout = "5s"

[store]
driver = "postgres"
dsn = "` + dsn + `"
op_timeout = "1s"

[bus]
driver = "local"

[presence]
driver = "sql"
dsn = "` + dsn + `"
op_timeout = "1s"

[tenants]
source = "sql"
dsn = "` + dsn + `"

[[listener]]
address = "127.0.0.1:0"
routes = ["sub", "pub", "rest"]

[log]
level = "info"
format = "json"

[observability]
address = "127.0.0.1:0"
`
}

// repoRoot — корень репозитория по исходному файлу теста: от
// test/sql-ha/<файл>.go на три каталога вверх. Бинарь serve и compose.yaml
// адресуются от него, а не от рабочего каталога прогона.
func repoRoot(t *testing.T) string {
	t.Helper()
	if _, file, _, ok := runtime.Caller(0); ok {
		if root := filepath.Dir(filepath.Dir(filepath.Dir(file))); isRepoRoot(root) {
			return root
		}
	}
	if wd, err := os.Getwd(); err == nil && isRepoRoot(wd) {
		return wd
	}
	t.Fatal("не удалось определить корень репозитория: нет test/sql-ha/compose.yaml")
	return ""
}

func isRepoRoot(path string) bool {
	_, err := os.Stat(filepath.Join(path, "test", "sql-ha", "compose.yaml"))
	return err == nil
}

// logBuffer — потокобезопасный буфер вывода serve: журнал пишут горутины
// процесса, тест читает из своей.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// serveProcess — настоящий bin/bsetup-pushd serve в отдельном процессе.
type serveProcess struct {
	cmd    *exec.Cmd
	out    *logBuffer
	exited chan struct{}
	err    error
}

// startServe запускает serve над файлом конфигурации. Процесс не получает
// собственного Setpgid: он наследует группу тест-бинару, и её целиком убирает
// runner (run.sh) при таймауте или аварийном выходе.
func startServe(t *testing.T, cfgPath string) *serveProcess {
	t.Helper()
	p := &serveProcess{
		cmd:    exec.Command(filepath.Join(repoRoot(t), serveBin), "serve", "-config", cfgPath),
		out:    &logBuffer{},
		exited: make(chan struct{}),
	}
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	require.NoErrorf(t, p.cmd.Start(), "serve обязан запускаться")
	go func() {
		p.err = p.cmd.Wait()
		close(p.exited)
	}()
	// Уборка регистрируется сразу после Start: SIGTERM, до 3 с ожидания,
	// затем Kill и reap. Wait зовётся одним владельцем — горутиной выше.
	t.Cleanup(p.stop)
	return p
}

func (p *serveProcess) stop() {
	if p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		return
	case <-time.After(3 * time.Second):
	}
	_ = p.cmd.Process.Kill()
	<-p.exited
}

func (p *serveProcess) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *serveProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	require.NoErrorf(t, p.cmd.Process.Signal(sig), "отправка сигнала %s serve", sig)
}

// has отвечает, есть ли в журнале запись с сообщением msg.
func (p *serveProcess) has(msg string) bool {
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			return true
		}
	}
	return false
}

// hasContaining отвечает, есть ли запись, чьё сообщение содержит sub. Нужно
// для отказа перечитывания: его сообщение длиннее одного маркера.
func (p *serveProcess) hasContaining(sub string) bool {
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if msg, ok := rec["msg"].(string); ok && strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// field — значение атрибута key первой записи с сообщением msg.
func (p *serveProcess) field(msg, key string) any {
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			return rec[key]
		}
	}
	return nil
}

// address ждёт записи msg и возвращает её атрибут address.
func (p *serveProcess) address(t *testing.T, msg string) string {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		return p.has("процесс запущен") && p.field(msg, "address") != nil
	}, 30*time.Second, 20*time.Millisecond, "serve обязан записать %q, вывод: %s", msg, p.out.String())
	address, _ := p.field(msg, "address").(string)
	require.NotEmptyf(t, address, "%q обязан нести фактический адрес", msg)
	return address
}

// startLiveServe пишет конфиг, запускает serve и возвращает процесс и адреса
// слушателя подписки и служебного слушателя.
func startLiveServe(t *testing.T, dsn string) (*serveProcess, string, string) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoErrorf(t, os.WriteFile(cfgPath, []byte(serveConfig(dsn)), 0o600),
		"конфиг serve обязан записываться")
	p := startServe(t, cfgPath)
	return p, p.address(t, "слушатель поднят"), p.address(t, "служебный слушатель поднят")
}

// prepareTenantRow заводит таблицу арендаторов на writer в схеме schema и
// вставляет включённую строку с ключом key. Живой процесс стартует уже с
// готовой схемой арендаторов.
func prepareTenantRow(t *testing.T, primary *url.URL, user, password, database, schema, id, key string) {
	t.Helper()
	dsn := multiHostURL(user, password, database, schema, endpointOf(primary))
	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, dsn, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "административное подключение к primary обязано открываться")
	defer func() { _ = db.Close() }()
	require.NoErrorf(t, sqldb.EnsureTenantSchema(t.Context(), db),
		"таблица арендаторов обязана заводиться")
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')`, id, key)
	require.NoErrorf(t, err, "строка арендатора %q обязана вставляться", id)
}

// insertReloadedTenant вставляет на новом writer арендатора, которого видит
// SIGHUP: id ha-reloaded, ключ k2, enabled, способ защиты network.
func insertReloadedTenant(t *testing.T, writer *url.URL, user, password, database, schema string) {
	t.Helper()
	dsn := multiHostURL(user, password, database, schema, endpointOf(writer))
	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, dsn, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "подключение к новому primary обязано открываться")
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')`, reloadedTenant, reloadedKey)
	require.NoErrorf(t, err, "строка арендатора %q обязана вставляться", reloadedTenant)
}

// failoverSchema заводит схему на текущем writer до переключения и убирает её
// с нового writer (standby) после: к моменту уборки старый primary мёртв, и
// DROP SCHEMA по его адресу отказал бы. Уборка — best effort: при отказе теста
// до promotion убирать неоткуда, а именованные тома стенда снимает runner.
func failoverSchema(t *testing.T, createDSN, dropDSN, name string) {
	t.Helper()
	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, createDSN, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "подключение для создания схемы %s обязано открываться", name)
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoErrorf(t, err, "схема %s обязана создаваться", name)
	require.NoErrorf(t, db.Close(), "подключение для создания схемы %s закрывается", name)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		db, err := sqldb.Open(ctx, sqldb.DriverPostgres, dropDSN, sqldb.Pool{OpTimeout: 5 * time.Second})
		if err != nil {
			return
		}
		defer func() { _ = db.Close() }()
		_, _ = db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE")
	})
}

// reloadTenantsViaSighup перечитывает арендаторов SIGHUP и ждёт успеха. Первое
// перечитывание после фенсинга может отказать на соединении пула арендаторов,
// пережившем старый primary: отказ виден записью «перечитывание конфигурации
// отвергнуто», и повторный SIGHUP перечитывает таблицу новым соединением — как
// производство следующим SIGHUP или периодом reload_interval.
func reloadTenantsViaSighup(t *testing.T, proc *serveProcess) {
	t.Helper()
	proc.signal(t, syscall.SIGHUP)
	require.Eventuallyf(t, func() bool {
		return proc.has("конфигурация перечитана") || proc.hasContaining("перечитывание конфигурации отвергнуто")
	}, 15*time.Second, 100*time.Millisecond, "первый SIGHUP обязан обработаться, вывод: %s", proc.out.String())
	if proc.has("конфигурация перечитана") {
		return
	}
	proc.signal(t, syscall.SIGHUP)
	require.Eventuallyf(t, func() bool {
		return proc.has("конфигурация перечитана")
	}, 15*time.Second, 100*time.Millisecond,
		"повторный SIGHUP обязан перечитать арендаторов, вывод: %s", proc.out.String())
}

// fencePrimary останавливает primary сигналом SIGKILL и ждёт подтверждения.
func fencePrimary(t *testing.T, st stand) {
	t.Helper()
	compose := composeArgs(t, st)
	dockerRun(t, append(compose, "kill", "-s", "SIGKILL", "primary")...)
	require.Eventuallyf(t, func() bool {
		id := strings.TrimSpace(dockerTry(append(compose, "ps", "-q", "primary")...))
		if id == "" {
			return true
		}
		return strings.TrimSpace(dockerTry("inspect", "-f", "{{.State.Running}}", id)) != "true"
	}, 10*time.Second, 100*time.Millisecond, "primary обязан остановиться после SIGKILL")
}

// promoteStandby повышает standby вызовом pg_promote и ждёт выхода из recovery.
func promoteStandby(t *testing.T, st stand) {
	t.Helper()
	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, st.standby.String(), sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "standby обязан открываться для promotion")
	defer func() { _ = db.Close() }()

	var promoted bool
	require.NoErrorf(t, db.QueryRowContext(t.Context(), "SELECT pg_promote(true, 10)").Scan(&promoted),
		"pg_promote обязан выполняться")
	require.Truef(t, promoted, "pg_promote обязан подтвердить promotion")

	require.Eventuallyf(t, func() bool {
		got, err := tryScalar(st.standby.String(), "SELECT pg_is_in_recovery()")
		return err == nil && got == "false"
	}, 15*time.Second, 200*time.Millisecond, "standby обязан выйти из recovery после promotion")
}

// resetSyncOn сбрасывает synchronous_standby_names на новом primary, чтобы
// последующие записи не ждали реплику, которой у нового primary нет.
func resetSyncOn(t *testing.T, writerDSN string) {
	t.Helper()
	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, writerDSN, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "новый primary обязан открываться")
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), "ALTER SYSTEM SET synchronous_standby_names = ''")
	require.NoErrorf(t, err, "сброс synchronous_standby_names обязан проходить")
	_, err = db.ExecContext(t.Context(), "SELECT pg_reload_conf()")
	require.NoErrorf(t, err, "reload конфигурации обязан проходить")
}

// composeArgs — базовая команда compose для стенда.
func composeArgs(t *testing.T, st stand) []string {
	t.Helper()
	return []string{"compose", "-p", st.project, "-f", filepath.Join(repoRoot(t), "test", "sql-ha", "compose.yaml")}
}

// dockerRun исполняет docker и требует успеха.
func dockerRun(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "docker %s: %s", strings.Join(args, " "), out)
	return string(out)
}

// dockerTry исполняет docker; неуспех — пустая строка.
func dockerTry(args ...string) string {
	cmd := exec.Command("docker", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return string(out)
}

// tryScalar исполняет запрос без требования успеха: нужен Eventually.
func tryScalar(dsn, statement string) (string, error) {
	db, err := sqldb.Open(context.Background(), sqldb.DriverPostgres, dsn, sqldb.Pool{OpTimeout: 3 * time.Second})
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	var got string
	if err := db.QueryRowContext(context.Background(), statement).Scan(&got); err != nil {
		return "", err
	}
	return got, nil
}

// signPrivate — подпись приватного канала (схема №1): HMAC-SHA1 ключом key от
// ASCII-записи идентификатора, hex в нижнем регистре.
func signPrivate(key, hexID string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(hexID))
	return hex.EncodeToString(mac.Sum(nil))
}

// channelID — значение query-параметра CHANNEL_ID для подписки на приватный
// канал: идентификатор с подписью.
func channelID(key, hexID string) string {
	return hexID + "." + signPrivate(key, hexID)
}

// publishText публикует тело text в приватный канал с ключом key по пути path
// (пустой — /bitrix/pub/ без префикса). HTTP 200 — только ACK приёма
// (ADR-0004), доказательство доставки — кадр на подписке.
func publishText(t *testing.T, base, path, channelHex, key, body string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+base+path+"?CHANNEL_ID="+channelID(key, channelHex),
		strings.NewReader(body))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Message-Expiry", "3600")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoErrorf(t, err, "публикация обязана принимать запрос")
	defer func() { _ = resp.Body.Close() }()
	require.Equalf(t, http.StatusOK, resp.StatusCode, "публикация %q обязана отвечать 200", body)
}

// incoming — сообщение из кадра ResponseBatch: mid и тело.
type incoming struct {
	mid  protocol.MessageID
	body string
}

// decodeFrame разбирает кадр бинарного режима по образцу
// test/acceptance/bitrix/codec.go.
func decodeFrame(raw []byte) ([]incoming, error) {
	var batch pb.ResponseBatch
	if err := proto.Unmarshal(raw, &batch); err != nil {
		return nil, err
	}
	var out []incoming
	for _, r := range batch.GetResponses() {
		for _, m := range r.GetOutgoingMessages().GetMessages() {
			id, err := protocol.MessageIDFromBytes(m.GetId())
			if err != nil {
				return nil, err
			}
			out = append(out, incoming{mid: id, body: m.GetBody()})
		}
	}
	return out, nil
}

// dialSubscribe открывает WebSocket-подписку binaryMode на приватный канал.
func dialSubscribe(t *testing.T, subAddr, channelHex, key string) *websocket.Conn {
	t.Helper()
	target := "ws://" + subAddr + "/bitrix/subws/?CHANNEL_ID=" + channelID(key, channelHex) + "&binaryMode=true"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, target, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoErrorf(t, err, "WebSocket-подписка обязана открываться")
	conn.SetReadLimit(1 << 24)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return conn
}

// readFrame читает один кадр с подписки и возвращает сообщения.
func readFrame(t *testing.T, conn *websocket.Conn, timeout time.Duration) []incoming {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	require.NoErrorf(t, err, "кадр подписки обязан приходить")
	msgs, err := decodeFrame(raw)
	require.NoErrorf(t, err, "кадр подписки обязан разбираться как ResponseBatch")
	return msgs
}

// longPoll — один запрос докачки binaryMode с курсором mid и префиксом path
// (пустой — /bitrix/sub/ без префикса арендатора).
func longPoll(t *testing.T, subAddr, path, channelHex, key, mid string) []incoming {
	t.Helper()
	target := "http://" + subAddr + path + "?CHANNEL_ID=" + channelID(key, channelHex) +
		"&binaryMode=true&mid=" + mid
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	require.NoErrorf(t, err, "запрос докачки обязан собираться")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	require.NoErrorf(t, err, "докачка обязана принимать запрос")
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело докачки обязано читаться")
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}
	require.Equalf(t, http.StatusOK, resp.StatusCode, "докачка обязана отвечать 200, тело: %q", raw)
	msgs, err := decodeFrame(raw)
	require.NoErrorf(t, err, "тело докачки обязано разбираться как ResponseBatch")
	return msgs
}

// httpStatus возвращает код ответа GET; отказ сети — ошибка теста.
func httpStatus(t *testing.T, target string) int {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(target)
	require.NoErrorf(t, err, "запрос %s обязан отвечать", target)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// tryStatus — код ответа GET без требования успеха: нужен Eventually.
func tryStatus(target string) (int, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// fetchBody — тело ответа GET; отказ — ошибка.
func fetchBody(target string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// waitWebSocketSubscribed ждёт, пока подписка WebSocket встанет в реестр:
// счётчик соединений поднимается после регистрации, и публикация до неё не
// была бы доставлена подписке без курсора.
func waitWebSocketSubscribed(t *testing.T, serviceAddr string) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		body, err := fetchBody("http://" + serviceAddr + "/metrics")
		if err != nil {
			return false
		}
		return strings.Contains(body, `bsetup_push_connections{transport="websocket"} 1`)
	}, 10*time.Second, 50*time.Millisecond, "подписка WebSocket обязана встать в реестр")
}

// historyOf читает всю историю канала и возвращает тела и mid по порядку.
func historyOf(
	ctx context.Context,
	t *testing.T,
	store *sqldb.Store,
	tenantID string,
	ref channel.Ref,
) ([]string, []protocol.MessageID) {
	t.Helper()
	msgs, err := store.Since(ctx, tenantID, []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться")
	bodies := make([]string, len(msgs))
	mids := make([]protocol.MessageID, len(msgs))
	for i, m := range msgs {
		bodies[i] = m.GetBody()
		id, err := protocol.MessageIDFromBytes(m.GetId())
		require.NoErrorf(t, err, "mid истории обязана разбираться")
		mids[i] = id
	}
	return bodies, mids
}
