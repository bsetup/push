//go:build backends

// Package sqlha — сквозные проверки отказоустойчивости SQL на стенде
// PostgreSQL primary/standby (test/sql-ha/compose.yaml, ADR-0083). Тесты идут
// только через test/sql-ha/run.sh: адреса опубликованных портов и имя проекта
// стенда приходят переменными окружения, а разрушающее переключение шага 4
// управляет контейнерами по имени проекта.
package sqlha

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Переменные стенда. DSN — одиночные URL опубликованных портов, project —
// имя проекта compose, которым run.sh снимает только этот стенд.
const (
	primaryDSNEnv = "TEST_POSTGRES_HA_PRIMARY_DSN"
	standbyDSNEnv = "TEST_POSTGRES_HA_STANDBY_DSN"
	projectEnv    = "TEST_POSTGRES_HA_PROJECT"
)

// stand — адреса стенда, которыми распоряжается run.sh.
type stand struct {
	primary *url.URL
	standby *url.URL
	project string
}

// requireStand отдаёт адреса стенда или останавливает тест. Без переменных
// окружения тест пропускается: пакет собирается и в make test/backends, где
// стенда HA нет. Частично заданный набор — отказ, а не пропуск: иначе
// недонастроенная HA-цель стала бы зелёной.
func requireStand(t *testing.T) stand {
	t.Helper()

	names := []string{primaryDSNEnv, standbyDSNEnv, projectEnv}
	set := 0
	for _, name := range names {
		if os.Getenv(name) != "" {
			set++
		}
	}
	switch {
	case set == 0:
		t.Skip("стенд make test/sql-ha не задан: нет TEST_POSTGRES_HA_PRIMARY_DSN, " +
			"TEST_POSTGRES_HA_STANDBY_DSN и TEST_POSTGRES_HA_PROJECT")
	case set < len(names):
		t.Fatalf("заданы не все переменные стенда make test/sql-ha: нужны все три; " +
			"недонастроенный стенд не считается пропуском")
	}

	parse := func(name string) *url.URL {
		u, err := url.Parse(os.Getenv(name))
		if err != nil {
			t.Fatalf("%s не разобран как URL", name)
		}
		if u.Scheme != "postgres" && u.Scheme != "postgresql" {
			t.Fatalf("%s обязан быть адресом postgres в форме URL", name)
		}
		if u.Hostname() == "" || u.Port() == "" {
			t.Fatalf("%s обязан нести хост и порт опубликованного адреса", name)
		}
		return u
	}
	primary := parse(primaryDSNEnv)
	standby := parse(standbyDSNEnv)
	if endpointOf(primary) == endpointOf(standby) {
		t.Fatalf("адреса primary и standby стенда обязаны различаться")
	}
	return stand{primary: primary, standby: standby, project: os.Getenv(projectEnv)}
}

// endpoint — хост и порт одного узла стенда.
type endpoint struct {
	host string
	port string
}

func endpointOf(u *url.URL) endpoint {
	return endpoint{host: u.Hostname(), port: u.Port()}
}

// multiHostURL собирает многоадресный URL PostgreSQL в том виде, в каком его
// понимает pgx: узлы через запятую в host, target_session_attrs=read-write
// выбирает записываемый сервер. connect_timeout=1 оставляет срок операции на
// следующий адрес, если первый молчит.
func multiHostURL(user, password, database, searchPath string, eps ...endpoint) string {
	hosts := make([]string, len(eps))
	for i, ep := range eps {
		hosts[i] = net.JoinHostPort(ep.host, ep.port)
	}
	u := &url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(user, password),
		Host:   strings.Join(hosts, ","),
		Path:   "/" + database,
	}
	q := url.Values{}
	q.Set("sslmode", "disable")
	q.Set("connect_timeout", "1")
	q.Set("target_session_attrs", "read-write")
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String()
}

// multiHostKeyValue собирает ту же строку в форме libpq ключ=значение: host и
// port — списками той же длины, значения с пробелами и кавычками экранируются.
func multiHostKeyValue(user, password, database, searchPath string, eps ...endpoint) string {
	hosts := make([]string, len(eps))
	ports := make([]string, len(eps))
	for i, ep := range eps {
		hosts[i] = ep.host
		ports[i] = ep.port
	}
	return "host=" + strings.Join(hosts, ",") +
		" port=" + strings.Join(ports, ",") +
		" user=" + kvQuote(user) +
		" password=" + kvQuote(password) +
		" dbname=" + kvQuote(database) +
		" search_path=" + kvQuote(searchPath) +
		" sslmode=disable connect_timeout=1 target_session_attrs=read-write"
}

func kvQuote(value string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

// runTag и spaceSeq различают схемы прогона: на одном сервере их заводит
// каждый тест, а остаток упавшего прогона не должен мешать следующему.
var (
	runTag = func() string {
		b := make([]byte, 3)
		if _, err := rand.Read(b); err != nil {
			panic(err)
		}
		return hex.EncodeToString(b)
	}()
	spaceSeq atomic.Int64
)

func spaceName() string {
	return fmt.Sprintf("bspush_ha_%s_%d", runTag, spaceSeq.Add(1))
}

// freshSchema заводит схему прогона на текущем writer и убирает её после
// теста. Схема, а не база: остальные проверки на той же СУБД не должны
// ждать создания базы.
func freshSchema(t *testing.T, adminDSN, name string) {
	t.Helper()

	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, adminDSN, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "административное подключение к primary обязано открываться")
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoErrorf(t, err, "схема %s обязана создаваться на writer", name)

	t.Cleanup(func() {
		ctx := context.Background()
		db, err := sqldb.Open(ctx, sqldb.DriverPostgres, adminDSN, sqldb.Pool{OpTimeout: 5 * time.Second})
		require.NoErrorf(t, err, "подключение для уборки схемы %s", name)
		defer func() { _ = db.Close() }()
		_, err = db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE")
		require.NoErrorf(t, err, "уборка схемы %s", name)
	})
}

// queryScalar исполняет запрос на одиночном адресе стенда и отдаёт первую
// колонку. Нужен, чтобы отличить primary от standby: иначе выбор writer
// доказывался бы на двух одинаковых серверах.
func queryScalar(t *testing.T, dsn, statement string) string {
	t.Helper()

	db, err := sqldb.Open(t.Context(), sqldb.DriverPostgres, dsn, sqldb.Pool{OpTimeout: 5 * time.Second})
	require.NoErrorf(t, err, "одиночный адрес стенда обязан открываться")
	defer func() {
		require.NoErrorf(t, db.Close(), "закрытие одиночного подключения")
	}()

	var got string
	require.NoErrorf(t, db.QueryRowContext(t.Context(), statement).Scan(&got), "запрос %q обязан отвечать", statement)
	return got
}

func mustChannel(t *testing.T, hexID string) channel.Ref {
	t.Helper()

	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала стенда обязан разбираться")
	return channel.Ref{Private: id}
}

// exerciseSQL открывает все три SQL-потребителя по одному адресу и выполняет
// настоящие запись и чтение: проверка связи и Ping не доказывают, что
// подключение попало на writer, — standby тоже отвечает на чтение.
func exerciseSQL(t *testing.T, dsn, tenantID, uid, signKey, body string, ref channel.Ref) {
	t.Helper()

	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	const opTimeout = 3 * time.Second

	st, err := sqldb.NewStore(ctx, sqldb.StoreOptions{
		Driver:     sqldb.DriverPostgres,
		DSN:        dsn,
		MessageTTL: time.Hour,
		ChannelTTL: time.Hour,
		OpTimeout:  opTimeout,
		Logger:     logger,
	})
	require.NoErrorf(t, err, "хранилище обязано собираться по многоадресному DSN")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "закрытие хранилища") })

	ids, err := st.Commit(ctx, tenantID, []push.Draft{{
		Message: &pb.OutgoingMessage{Body: body, Expiry: 3600},
		Rcpt:    []channel.Ref{ref},
	}})
	require.NoErrorf(t, err, "партия обязана фиксироваться на writer, а не падать на read-only адресе")
	require.Lenf(t, ids, 1, "одно сообщение — один mid")
	require.Falsef(t, ids[0].IsZero(), "выданный mid не нулевой")
	history, err := st.Since(ctx, tenantID, []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться с того же writer")
	require.Lenf(t, history, 1, "записанное сообщение обязано вернуться из истории")
	require.Equalf(t, body, history[0].GetBody(), "тело обязано читаться тем же адресом")

	pr, err := sqldb.NewPresence(ctx, sqldb.PresenceOptions{
		DSN:         dsn,
		OnlineTTL:   time.Minute,
		OnlineDelta: time.Second,
		OpTimeout:   opTimeout,
		Logger:      logger,
	})
	require.NoErrorf(t, err, "присутствие обязано собираться по многоадресному DSN")
	t.Cleanup(func() { require.NoErrorf(t, pr.Close(), "закрытие присутствия") })

	require.NoErrorf(t, pr.Touch(ctx, tenantID, []channel.Ref{ref}), "метка присутствия обязана ставиться")
	online, err := pr.Online(ctx, tenantID, []channel.Ref{ref})
	require.NoErrorf(t, err, "присутствие обязано отвечать")
	require.Equalf(t, []bool{true}, online, "только что отмеченный канал обязан быть онлайн")
	require.NoErrorf(t, pr.PublishStats(ctx, push.ProcessStats{UID: uid, PID: 1, Version: "sql-ha"}),
		"запись процесса обязана публиковаться")
	procs, err := pr.Processes(ctx)
	require.NoErrorf(t, err, "реестр процессов обязан читаться")
	found := false
	for _, proc := range procs {
		if proc.UID == uid {
			found = true
			break
		}
	}
	require.Truef(t, found, "опубликованная запись процесса %q обязана быть в реестре", uid)

	db, err := sqldb.Open(ctx, sqldb.DriverPostgres, dsn, sqldb.Pool{OpTimeout: opTimeout})
	require.NoErrorf(t, err, "база арендаторов обязана открываться по многоадресному DSN")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "закрытие базы арендаторов") })
	require.NoErrorf(t, sqldb.EnsureTenantSchema(ctx, db), "таблица арендаторов обязана заводиться на writer")
	_, err = db.ExecContext(ctx,
		`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')`, tenantID, signKey)
	require.NoErrorf(t, err, "строка арендатора обязана вставляться на writer")
	loaded, err := tenant.NewSQLSource(db.DB, config.Limits{}, logger).Load(ctx)
	require.NoErrorf(t, err, "источник арендаторов обязан читать таблицу")
	require.Lenf(t, loaded, 1, "в таблице обязана быть ровно строка этого арендатора")
	require.Equalf(t, tenantID, loaded[0].ID, "строка арендатора обязана читаться тем же адресом")
}

// silentListener принимает TCP-соединения и не отвечает на стартовый пакет
// pgwire: так выглядит зависший первый адрес. Клиент обязан исчерпать только
// свой connect_timeout и перейти ко второму адресу.
type silentListener struct {
	ln       net.Listener
	mu       sync.Mutex
	closed   bool
	conns    []net.Conn
	accepted atomic.Int64
}

func startSilent(t *testing.T) *silentListener {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "молчащий TCP-адрес обязан открываться")

	s := &silentListener{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = conn.Close()
				return
			}
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			s.accepted.Add(1)
		}
	}()
	t.Cleanup(func() {
		s.mu.Lock()
		s.closed = true
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.conns = nil
		s.mu.Unlock()
		_ = ln.Close()
	})
	return s
}

func (s *silentListener) endpoint() endpoint {
	addr, ok := s.ln.Addr().(*net.TCPAddr)
	if !ok {
		panic("silentListener: адрес слушателя не TCP")
	}
	return endpoint{host: "127.0.0.1", port: strconv.Itoa(addr.Port)}
}
