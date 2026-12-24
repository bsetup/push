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
	chanPrivate = "aa000000000000000000000000000001"
	chanPublic  = "bb000000000000000000000000000002"
	chanOther   = "cc000000000000000000000000000003"

	testKey = "ключ подписи стенда"

	testPeerAddr = "203.0.113.7:5555"

	testPoll = 150 * time.Millisecond
)

// Значения выписаны отдельно от defaults, чтобы тест не подстраивался под них.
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

type harness struct {
	server  *Server
	handler http.Handler
	core    *push.Core
	tenants *tenant.Registry
	logs    *logBuffer
}

type tuning struct {
	Options
	Limits config.Limits

	BufferBytes int64

	Presence push.Presence

	Store push.Store

	Bus push.Bus

	// Now — часы ограничителя; nil выбирает системные.
	Now func() time.Time
}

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
		// Реестр строится после tune, чтобы наследовать те же лимиты, что ядро.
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

func newFullHarness(t testing.TB, tune ...func(*tuning)) *harness {
	t.Helper()
	return newHarness(t, allRoutes(), tune...)
}

func (h *harness) do(r *http.Request) *http.Response {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	return rec.Result()
}

func (h *harness) tenantOf(t *testing.T, clientID, host string) *tenant.Tenant {
	t.Helper()
	tn, err := h.tenants.Resolve(t.Context(), tenant.Selector{ClientID: clientID, Host: host})
	require.NoErrorf(t, err, "арендатор обязан резолвиться по clientId %q и хосту %q", clientID, host)
	return tn
}

// mid берётся из истории, поэтому сообщение должно иметь expiry > 0.
func (h *harness) publish(t *testing.T, hexChannel, body string, expiry uint32) protocol.MessageID {
	t.Helper()
	tn := h.tenantOf(t, "", "")
	refs := []channel.Ref{{Private: mustID(t, hexChannel)}}

	// Непустой mid мог принадлежать предыдущему сообщению.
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

// Ожидание истории растянуло бы публикации за окно коалесцирования.
func (h *harness) publishFast(t *testing.T, hexChannel, body string) {
	t.Helper()
	_, err := h.core.Publish(t.Context(), h.publishRequest(t, hexChannel, body))
	require.NoErrorf(t, err, "публикация в канал %s обязана проходить", hexChannel)
}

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

func get(t *testing.T, target string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	r.RemoteAddr = testPeerAddr
	return r
}

func subscribeTarget(t *testing.T, hexChannel string, query ...string) string {
	t.Helper()
	return subscribeTargetRaw(channelID(t, hexChannel), query...)
}

func subscribeTargetRaw(channelID string, query ...string) string {
	return strings.Join(append([]string{"/bitrix/sub/?CHANNEL_ID=" + channelID}, query...), "&")
}

// Подпись вычисляется независимо от channel.Verifier, чтобы не проверять код им самим.
func signPrivate(t *testing.T, hexID string) string {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte(hexID))
	return hex.EncodeToString(mac.Sum(nil))
}

func channelID(t *testing.T, hexID string) string {
	t.Helper()
	return hexID + "." + signPrivate(t, hexID)
}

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

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
