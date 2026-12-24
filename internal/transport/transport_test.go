package transport

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

const (
	// Идентификаторы каналов: настоящие порождаются как md5, тестам важна
	// только различимость.
	chanPrivate = "aa000000000000000000000000000001"
	chanPublic  = "bb000000000000000000000000000002"
	chanOther   = "cc000000000000000000000000000003"

	// Ключ подписи арендатора: байты строки как есть, без hex-декодирования
	// (FR-04).
	testKey = "ключ подписи стенда"

	// testPeerAddr — адрес пира запроса (TEST-NET-3, RFC 5737): без него
	// RemoteAddr пуст и адрес источника не определяется.
	testPeerAddr = "203.0.113.7:5555"

	// testPoll — таймаут long-polling в тестах. Умолчание defaultPollTimeout
	// проверяет TestDefaultPollTimeoutIsFortySeconds: ждать его по-настоящему
	// в каждом случае означало бы долгий прогон пакета.
	testPoll = 150 * time.Millisecond
)

// testPaths повторяет умолчания [paths] дословно, как testLimits в
// internal/push выписывает умолчания FR-33: если умолчание изменится, тест
// скажет об этом прямо, а не подстроится.
func testPaths() config.Paths {
	return config.Paths{
		Sub:   "/bitrix/sub/",
		SubWS: "/bitrix/subws/",
		Pub:   "/bitrix/pub/",
		Rest:  "/bitrix/rest/",
	}
}

func testLimits() config.Limits {
	return config.Limits{
		MaxPayload:            1048576,
		MaxMessagesPerRequest: 100,
		MaxChannelsPerRequest: 100,
		MaxConnPerChannel:     100,
		MessageTTL:            config.Duration(24 * time.Hour),
		ChannelTTL:            config.Duration(24 * time.Hour),
		OnlineTTL:             config.Duration(120 * time.Second),
		OnlineDelta:           config.Duration(10 * time.Second),
	}
}

func allRoutes() []string {
	return []string{config.RouteSub, config.RoutePub, config.RouteRest}
}

// harness — транспорт, собранный так же, как его собирает internal/app, плюс
// доступ к ядру: тесту нужно публиковать сообщения тем же путём, каким это
// делает маршрут /pub/.
type harness struct {
	server  *Server
	handler http.Handler
	core    *push.Core
	tenants *tenant.Registry
	logs    *logBuffer
}

// tuning — настройки случая: зависимости транспорта плюс лимиты, на которых
// собираются ядро и реестр арендаторов. Лимиты живут здесь, а не в Options:
// поарендный предел транспорт спрашивает у ядра (NFR-12). Исключение — места
// соединений процесса и адреса: они не поарендные, ядро соединения до
// подписки не видит, и транспорт получает их полями Options (ADR-0056).
type tuning struct {
	Options
	Limits config.Limits

	// BufferBytes — предел буфера писателя в байтах (server.max_buffer_bytes,
	// ADR-0043); ноль — умолчание реестра, мегабайт. Переполнение проверяется
	// малым пределом: гонять мегабайт ради одного утверждения незачем.
	BufferBytes int64

	// Presence — драйвер присутствия. Подменяется случаю, которому нужно
	// увидеть сами вызовы Touch, а не их последствия.
	Presence push.Presence

	// Store — хранилище. Подменяется случаю про порядок операций: ему нужен
	// инструментированный Commit, а остальным — обычный memory.
	Store push.Store

	// Bus — шина. Подменяется случаю, поток шины которому подаёт сам тест;
	// остальным хватает local.
	Bus push.Bus

	// Now — часы ограничителя частоты. Замёрзшие часы нужны случаю, которому
	// корзина не должна восполняться посреди проверки; nil — системные.
	Now func() time.Time
}

// newHarness поднимает слушатель с набором маршрутов routes. Ядро собирается
// после применения tune: так случай может задать собственные лимиты, и они
// дойдут и до ядра, и до реестра арендаторов — иначе поарендный предел
// проверялся бы против чужого значения.
func newHarness(t testing.TB, routes []string, tune ...func(*tuning)) *harness {
	t.Helper()
	logs := newLogBuffer()
	o := tuning{
		Options: Options{
			Paths:       testPaths(),
			Logger:      logs.logger(),
			PollTimeout: testPoll,
		},
		Limits: testLimits(),
	}
	for _, f := range tune {
		f(&o)
	}
	if o.Tenants == nil {
		// Реестр строится после tune и на тех же лимитах, что и ядро:
		// единственный арендатор наследует секцию [limits] целиком, и
		// собранный заранее реестр нёс бы лимиты, которых случай не задавал.
		o.Tenants = testTenants(t, o.Limits)
	}
	if o.Core == nil {
		o.Core = newCore(&o)
	}

	srv, err := New(o.Options)
	require.NoErrorf(t, err, "транспорт обязан собираться на корректных зависимостях")
	h, err := srv.Handler(routes)
	require.NoErrorf(t, err, "обработчик слушателя с маршрутами %v обязан собираться", routes)

	reg, _ := o.Tenants.(*tenant.Registry)
	return &harness{server: srv, handler: h, core: o.Core, tenants: reg, logs: logs}
}

// newCore собирает ядро так же, как internal/app, с подменяемыми зависимостями:
// случаю про порядок операций нужен инструментированный Store, случаю про
// присутствие — свой Presence, случаю про поток шины — своя Bus, а остальным
// хватает memory.
func newCore(o *tuning) *push.Core {
	presence := o.Presence
	if presence == nil {
		presence = memory.NewPresence(memory.PresenceOptions{
			OnlineTTL: o.Limits.OnlineTTL.Duration(), OnlineDelta: o.Limits.OnlineDelta.Duration(),
		})
	}
	store := o.Store
	if store == nil {
		store = memory.NewStore(memory.StoreOptions{
			MessageTTL: o.Limits.MessageTTL.Duration(), ChannelTTL: o.Limits.ChannelTTL.Duration(),
		})
	}
	bus := o.Bus
	if bus == nil {
		bus = memory.NewBus()
	}
	return push.New(push.Options{
		Store:    store,
		Bus:      bus,
		Presence: presence,
		Hub:      hub.New(hub.Options{BufferBytes: o.BufferBytes, Logger: o.Logger}),
		Origin:   "host-1-84213-9f2c7a1b",
		Limits:   o.Limits,
		Logger:   o.Logger,
		Now:      o.Now,
	})
}

// newFullHarness — слушатель со всеми тремя маршрутами, как в пресете
// standalone.
func newFullHarness(t testing.TB, tune ...func(*tuning)) *harness {
	t.Helper()
	return newHarness(t, allRoutes(), tune...)
}

// do прогоняет запрос через обработчик слушателя.
func (h *harness) do(r *http.Request) *http.Response {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	return rec.Result()
}

// tenantOf резолвит арендатора так же, как это делает транспорт.
func (h *harness) tenantOf(t *testing.T, clientID, host string) *tenant.Tenant {
	t.Helper()
	tn, err := h.tenants.Resolve(t.Context(), tenant.Selector{ClientID: clientID, Host: host})
	require.NoErrorf(t, err, "арендатор обязан резолвиться по clientId %q и хосту %q", clientID, host)
	return tn
}

// publish отправляет сообщение в приватный канал доверенным источником, тем же
// путём, что маршрут /pub/, и возвращает mid после записи в хранилище. Publish
// ждёт исполнения своей группы (ADR-0039), и к его возврату запись состоялась.
// Mid берётся из истории: это LastID, ставший больше значения до публикации,
// поэтому у сообщения должен быть expiry > 0.
func (h *harness) publish(t *testing.T, hexChannel, body string, expiry uint32) protocol.MessageID {
	t.Helper()
	tn := h.tenantOf(t, "", "")
	refs := []channel.Ref{{Private: mustID(t, hexChannel)}}

	// Ждать «непустой mid» нельзя: у канала с историей он непуст и до
	// публикации, и тест получил бы идентификатор предыдущего сообщения.
	before, err := h.core.LastID(t.Context(), tn, refs)
	require.NoErrorf(t, err, "последний идентификатор канала %s обязан читаться", hexChannel)

	_, err = h.core.Publish(t.Context(), push.PublishRequest{
		Tenant: tn,
		Trust:  push.Trusted,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{
					Receivers: []*pb.Receiver{{Id: idBytes(t, hexChannel), IsPrivate: true}},
					Body:      body,
					Expiry:    expiry,
				}},
			}},
		}}},
	})
	require.NoErrorf(t, err, "публикация в канал %s обязана проходить", hexChannel)

	var last protocol.MessageID
	require.Eventuallyf(t, func() bool {
		id, err := h.core.LastID(t.Context(), tn, refs)
		last = id
		return err == nil && id.Compare(before) > 0
	}, 2*time.Second, time.Millisecond, "запись публикации в хранилище обязана состояться (ADR-0039)")
	return last
}

// publishFast публикует, не дожидаясь записи в хранилище: случаю про
// коалесцирование важна частота публикаций, а не история, и ожидание записи
// растянуло бы её за пределы окна.
func (h *harness) publishFast(t *testing.T, hexChannel, body string) {
	t.Helper()
	_, err := h.core.Publish(t.Context(), h.publishRequest(t, hexChannel, body))
	require.NoErrorf(t, err, "публикация в канал %s обязана проходить", hexChannel)
}

// publishRequest — доверенная публикация одного сообщения с записью в историю.
func (h *harness) publishRequest(t *testing.T, hexChannel, body string) push.PublishRequest {
	t.Helper()
	return push.PublishRequest{
		Tenant: h.tenantOf(t, "", ""),
		Trust:  push.Trusted,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{
					Receivers: []*pb.Receiver{{Id: idBytes(t, hexChannel), IsPrivate: true}},
					Body:      body,
					Expiry:    3600,
				}},
			}},
		}}},
	}
}

// testTenants — реестр арендаторов тем же путём, каким его собирает
// internal/app: через конфигурацию, а не сборкой структуры руками. Без
// tenants — единственный арендатор default с ключом testKey и лимитами limits:
// однопортальная установка (ADR-0067).
func testTenants(t testing.TB, limits config.Limits, tenants ...config.Tenant) *tenant.Registry {
	t.Helper()
	if len(tenants) == 0 {
		tenants = []config.Tenant{{ID: "default", Key: testKey, Enabled: true, Limits: limits}}
	}
	reg := tenant.FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1"},
		Limits:     limits,
		TenantList: tenants,
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	return reg
}

// get — GET-запрос с адресом пира: без него RemoteAddr пуст и адрес источника
// не определяется.
func get(t *testing.T, target string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	r.RemoteAddr = testPeerAddr
	return r
}

// subscribeTarget — путь подписки на приватный канал с подписью схемы №1.
func subscribeTarget(t *testing.T, hexChannel string, query ...string) string {
	t.Helper()
	return subscribeTargetRaw(channelID(t, hexChannel), query...)
}

// subscribeTargetRaw — путь подписки на готовое значение CHANNEL_ID: пара
// private:public собирается иначе, чем одиночный приватный канал.
func subscribeTargetRaw(channelID string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/sub/?CHANNEL_ID=" + channelID}, query...), "&")
}

// signPrivate — подпись приватного канала, схема №1: HMAC от ASCII-записи
// идентификатора. Тест считает её сам, а не через channel.Verifier: иначе он
// проверял бы реализацию самой собой.
func signPrivate(t *testing.T, hexID string) string {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte(hexID))
	return hex.EncodeToString(mac.Sum(nil))
}

// channelID — значение query-параметра CHANNEL_ID для подписки на приватный
// канал: маршрут sub требует подписи (site/content/docs/compatibility/requests.md §3.5).
func channelID(t *testing.T, hexID string) string {
	t.Helper()
	return hexID + "." + signPrivate(t, hexID)
}

// channelPair — значение CHANNEL_ID для пары private:public со схемой подписи
// №2. Эта подпись обязательна всегда, вне зависимости от доверенности маршрута
// (FR-06, site/content/docs/compatibility/requests.md §3.5).
func channelPair(t *testing.T, privHex, pubHex string) string {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte(privHex + ":" + pubHex))
	return privHex + ":" + pubHex + "." + hex.EncodeToString(mac.Sum(nil))
}

func idBytes(t *testing.T, hexID string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан быть hex", hexID)
	return raw
}

func mustID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return id
}

// logBuffer собирает записи журнала транспорта: часть требований проверяется
// по журналу, например запись об отклонённом признаке v5 (FR-48) и request_id
// (NFR-15).
type logBuffer struct {
	mu      sync.Mutex
	records []map[string]any
}

func newLogBuffer() *logBuffer { return &logBuffer{} }

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

func (b *logBuffer) Write(p []byte) (int, error) {
	var rec map[string]any
	if err := json.Unmarshal(p, &rec); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.records = append(b.records, rec)
	return len(p), nil
}

// find возвращает первую запись с сообщением msg.
func (b *logBuffer) find(msg string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.records {
		if rec["msg"] == msg {
			return rec, true
		}
	}
	return nil, false
}

// count — число записей с сообщением msg.
func (b *logBuffer) count(msg string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, rec := range b.records {
		if rec["msg"] == msg {
			n++
		}
	}
	return n
}

func (b *logBuffer) all() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.records...)
}

// discardLogger — логгер, ничего не пишущий: реестр соединений сообщает о
// закрытии не по воле клиента (NFR-13), и в тестах эти записи только шумят.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
