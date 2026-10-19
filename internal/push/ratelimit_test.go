package push

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/tenant"
)

// Адреса источников запроса: ограничитель считает частоту по паре
// (арендатор, адрес), и тестам важна только их различимость.
const (
	clientA = "10.0.0.1"
	clientB = "10.0.0.2"
)

// rateClock — управляемые часы ограничителя. Проверять восполнение корзины
// ожиданием реальной секунды означало бы платить секундой за каждое
// утверждение.
type rateClock struct {
	mu sync.Mutex
	at time.Time
}

func newRateClock() *rateClock { return &rateClock{at: base} }

func (c *rateClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *rateClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// rateLimits — лимиты с включённым ограничителем и заданными порогами.
func rateLimits(pubRPS, pubBurst, subRPS, subBurst int) config.Limits {
	l := testLimits()
	l.RateLimitEnabled = true
	l.RateLimitPubRPS, l.RateLimitPubBurst = pubRPS, pubBurst
	l.RateLimitSubRPS, l.RateLimitSubBurst = subRPS, subBurst
	return l
}

// allowed — сколько запросов подряд ограничитель пропустил, прежде чем отказать.
func allowed(t *testing.T, core *Core, tn *tenant.Tenant, class RateClass, client string, attempts int) int {
	t.Helper()
	passed := 0
	for range attempts {
		if err := core.Allow(tn, class, client); err != nil {
			assert.Equalf(t, protocol.CodeTooManyConnections, codeOf(t, err),
				"отказ ограничителя частоты обязан нести код %d — тот же 4029 → HTTP 429, что и у max_conn_per_channel (docs/configuration.md §5)",
				int(protocol.CodeTooManyConnections))
			return passed
		}
		passed++
	}
	return passed
}

// Умолчание — выключенный ограничитель (FR-36, ADR-0018): у оригинала
// maxRequestsPerSecond объявлен, но не читается, и включение защиты в момент
// миграции меняло бы принимаемый трафик без решения эксплуатанта.
func TestRateLimitIsOffByDefault(t *testing.T) {
	const attempts = 1000

	t.Run("умолчания FR-33", func(t *testing.T) {
		core := newCore(t, Options{Limits: testLimits(), Now: newRateClock().Now})
		tn := testTenant(t)

		assert.Equalf(t, attempts, allowed(t, core, tn, RatePub, clientA, attempts),
			"с умолчаниями FR-33 ограничитель обязан пропускать всё: rate_limit_enabled = false")
		assert.Equalf(t, attempts, allowed(t, core, tn, RateSub, clientA, attempts),
			"выключенный ограничитель не действует ни на одном классе маршрутов")
	})

	// Пороги без выключателя не действуют — ровно то, о чём предупреждает
	// валидатор конфигурации («значения игнорируются»). Без этого случая
	// «выключено» было бы неотличимо от «порог не задан», и проверка проходила
	// бы вхолостую при любом обращении с выключателем.
	t.Run("пороги заданы, выключатель нет", func(t *testing.T) {
		limits := rateLimits(5, 1, 5, 1)
		limits.RateLimitEnabled = false
		core := newCore(t, Options{Limits: limits, Now: newRateClock().Now})
		tn := testTenant(t)

		assert.Equalf(t, attempts, allowed(t, core, tn, RatePub, clientA, attempts),
			"пороги при rate_limit_enabled = false обязаны игнорироваться целиком (ADR-0018)")
		assert.Equalf(t, attempts, allowed(t, core, tn, RateSub, clientA, attempts),
			"пороги при rate_limit_enabled = false обязаны игнорироваться на обоих классах маршрутов")
	})
}

// Включённый ограничитель пропускает всплеск размером burst и отказывает
// следующему запросу кодом 4029 → HTTP 429 (docs/configuration.md §5).
func TestRateLimitRefusesBeyondBurst(t *testing.T) {
	const burst = 3
	core := newCore(t, Options{Limits: rateLimits(5, burst, 5, burst), Now: newRateClock().Now})
	tn := testTenant(t)

	assert.Equalf(t, burst, allowed(t, core, tn, RatePub, clientA, burst+5),
		"всплеск в %d запросов обязан пройти целиком, а %d-й — получить отказ", burst, burst+1)
}

// Корзина восполняется временем: через 1/rps появляется ровно один токен.
// Иначе ограничитель был бы не token bucket, а разовой квотой на весь процесс.
func TestRateLimitRefillsOverTime(t *testing.T) {
	const rps = 4
	c := newRateClock()
	core := newCore(t, Options{Limits: rateLimits(rps, 1, rps, 1), Now: c.Now})
	tn := testTenant(t)

	require.Equalf(t, 1, allowed(t, core, tn, RatePub, clientA, 2), "burst = 1 пропускает ровно один запрос")

	c.Advance(time.Second / rps)

	assert.Equalf(t, 1, allowed(t, core, tn, RatePub, clientA, 2),
		"через 1/rps (%s) обязан восполниться ровно один токен", time.Second/rps)
}

// Восполнение упирается в burst: простоявшая сутки корзина не даёт накопить
// суточную квоту и выпустить её одним залпом.
func TestRateLimitRefillStopsAtBurst(t *testing.T) {
	const burst = 2
	c := newRateClock()
	core := newCore(t, Options{Limits: rateLimits(5, burst, 5, burst), Now: c.Now})
	tn := testTenant(t)

	require.Equalf(t, burst, allowed(t, core, tn, RatePub, clientA, burst+1), "всплеск обязан пройти целиком")

	c.Advance(24 * time.Hour)

	assert.Equalf(t, burst, allowed(t, core, tn, RatePub, clientA, burst+5),
		"сутки простоя обязаны восполнить корзину не выше burst = %d", burst)
}

// У классов маршрутов свои пороги и свой счёт: /pub/ — доверенный внутренний
// трафик, /sub/ и /rest/ обращены к браузеру, уместные частоты у них разные
// (ADR-0018).
func TestRateLimitCountsClassesApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 1, 5, 3), Now: newRateClock().Now})
	tn := testTenant(t)

	require.Equalf(t, 1, allowed(t, core, tn, RatePub, clientA, 5), "порог pub — свой")

	assert.Equalf(t, 3, allowed(t, core, tn, RateSub, clientA, 5),
		"исчерпание корзины pub не должно отражаться на sub: пороги и счёт у классов раздельные")
}

// Счёт идёт по источнику запроса: всплеск одного клиента не отражается на
// остальных — иначе один шумный адрес отключал бы весь портал.
func TestRateLimitCountsClientsApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 2, 5, 2), Now: newRateClock().Now})
	tn := testTenant(t)

	require.Equalf(t, 2, allowed(t, core, tn, RatePub, clientA, 5), "корзина клиента %s обязана исчерпаться", clientA)

	assert.Equalf(t, 2, allowed(t, core, tn, RatePub, clientB, 5),
		"клиент %s не должен расплачиваться за всплеск клиента %s", clientB, clientA)
}

// Частота считается поарендно (FR-44): одинаковый адрес у двух порталов — два
// независимых счёта, как и всё остальное в мультиарендной установке (FR-43).
func TestRateLimitCountsTenantsApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 2, 5, 2), Now: newRateClock().Now})
	first, second := twoTenants(t)

	require.Equalf(t, 2, allowed(t, core, first, RatePub, clientA, 5), "корзина арендатора %q исчерпана", first.ID)

	assert.Equalf(t, 2, allowed(t, core, second, RatePub, clientA, 5),
		"арендатор %q не должен расплачиваться за всплеск арендатора %q", second.ID, first.ID)
}

// Пороги переопределяются поарендно (FR-44), как и остальные лимиты: арендатор
// со своим значением упирается в него, а не в общее.
func TestRateLimitThresholdsComeFromTenant(t *testing.T) {
	tight := testLimits()
	tight.RateLimitPubBurst = 1
	reg := tenant.NewRegistry(
		tenant.Default{Key: testKey, Algo: "sha1", Limits: testLimits()},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-tight", Key: testKey, Enabled: true, Limits: tight},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), "", "")
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	core := newCore(t, Options{Limits: rateLimits(5, 4, 5, 4), Now: newRateClock().Now})

	assert.Equalf(t, tight.RateLimitPubBurst, allowed(t, core, tn, RatePub, clientA, 6),
		"burst арендатора (%d) обязан действовать вместо общего (%d)", tight.RateLimitPubBurst, 4)
}

// Арендатор может включить ограничитель себе, даже когда общий выключен:
// tenant[].limits переопределяет любой ключ [limits] (docs/configuration.md §5).
func TestRateLimitEnabledByTenantAlone(t *testing.T) {
	own := testLimits()
	own.RateLimitEnabled = true
	own.RateLimitPubRPS, own.RateLimitPubBurst = 5, 2
	reg := tenant.NewRegistry(
		tenant.Default{Key: testKey, Algo: "sha1", Limits: testLimits()},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-guarded", Key: testKey, Enabled: true, Limits: own},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), "", "")
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	core := newCore(t, Options{Limits: testLimits(), Now: newRateClock().Now})

	assert.Equalf(t, own.RateLimitPubBurst, allowed(t, core, tn, RatePub, clientA, 6),
		"арендатор обязан уметь включить ограничитель себе при общем rate_limit_enabled = false")
}

// Включённый ограничитель без порога не ограничивает ничего: ноль означает «не
// задано», а не «ноль запросов в секунду». Класс с незаданным rps остаётся
// свободным, даже когда соседний ограничен.
func TestRateLimitWithoutThresholdLimitsNothing(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(0, 0, 5, 1), Now: newRateClock().Now})
	tn := testTenant(t)

	const attempts = 500
	assert.Equalf(t, attempts, allowed(t, core, tn, RatePub, clientA, attempts),
		"rate_limit_pub_rps = 0 — порог не задан, ограничивать нечем")
	assert.Equalf(t, 1, allowed(t, core, tn, RateSub, clientA, attempts),
		"незаданный порог одного класса не отменяет заданный порог другого")
}

// Незаданный burst берётся из rps: корзина нулевой ёмкости отклоняла бы всё,
// и включение ограничителя одним лишь rps отключало бы портал целиком.
func TestRateLimitBurstDefaultsToRPS(t *testing.T) {
	const rps = 3
	core := newCore(t, Options{Limits: rateLimits(rps, 0, rps, 0), Now: newRateClock().Now})
	tn := testTenant(t)

	assert.Equalf(t, rps, allowed(t, core, tn, RatePub, clientA, rps+3),
		"при незаданном burst ёмкость корзины — секундная норма rps = %d, а не ноль", rps)
}

// Корзины не копятся вечно: адресов у интернет-портала больше, чем памяти у
// процесса. Восполнившаяся до края корзина неотличима от новой, поэтому её
// удаление не меняет ни одного решения ограничителя.
func TestRateLimitForgetsIdleClients(t *testing.T) {
	const (
		sweepAt = 8
		rps     = 5
		burst   = 2
	)
	c := newRateClock()
	l := newLimiter(c.Now)
	l.sweepAt = sweepAt

	for i := range sweepAt {
		require.Truef(t, l.allow(rateKey{tenant: "portal-a", client: fmt.Sprintf("10.0.1.%d", i)}, rps, burst),
			"первый запрос клиента №%d обязан проходить", i)
	}
	require.Equalf(t, sweepAt, l.size(), "до порога уборки корзины обязаны накапливаться")

	c.Advance(time.Second)
	require.Truef(t, l.allow(rateKey{tenant: "portal-a", client: "10.0.2.1"}, rps, burst),
		"запрос, пересекающий порог уборки, обязан проходить как обычно")

	assert.LessOrEqualf(t, l.size(), 1, "восполнившиеся корзины обязаны выбывать: их хранение — чистый рост памяти")
}

// Уборка выносит только восполнившиеся корзины. Исчерпанная обязана пережить
// её: иначе шумный клиент обходил бы ограничитель, дождавшись, пока чужие
// подключения дотолкают реестр до порога уборки.
func TestRateLimitKeepsSpentBucketsThroughSweep(t *testing.T) {
	const (
		sweepAt = 4
		rps     = 5
		burst   = 2
	)
	l := newLimiter(newRateClock().Now)
	l.sweepAt = sweepAt

	spent := rateKey{tenant: "portal-a", client: clientA}
	for range burst {
		require.Truef(t, l.allow(spent, rps, burst), "всплеск клиента %s обязан пройти целиком", clientA)
	}
	require.Falsef(t, l.allow(spent, rps, burst), "корзина клиента %s обязана исчерпаться", clientA)

	// Чужие подключения дотягивают реестр до порога уборки, не сдвигая часов.
	for i := range sweepAt {
		require.Truef(t, l.allow(rateKey{tenant: "portal-a", client: fmt.Sprintf("10.0.4.%d", i)}, rps, burst),
			"первый запрос клиента №%d обязан проходить", i)
	}

	assert.Falsef(t, l.allow(spent, rps, burst),
		"исчерпанная корзина обязана пережить уборку: выносится только восполнившаяся до края")
}

// Ограничитель зовут из горутин всех соединений сразу — гонок в нём быть не
// должно (NFR-02). Проверка имеет смысл только под -race.
func TestRateLimitUnderConcurrentCalls(t *testing.T) {
	const (
		callers = 16
		rounds  = 100
	)
	core := newCore(t, Options{Limits: rateLimits(1000, 1000, 1000, 1000), Now: time.Now})
	tn := testTenant(t)

	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := fmt.Sprintf("10.0.3.%d", i%4)
			for range rounds {
				_ = core.Allow(tn, RateClass(i%2), client)
			}
		}()
	}
	wg.Wait()
}

// Уборка корзин не превращает каждый новый источник в проход по всему
// реестру. На коде до шага 23 порог уборки не растёт после уборки, которая
// никого не вынесла, и при потоке новых адресов, ни один из которых не успел
// восполниться, каждый запрос платит O(n) под общей блокировкой (П4-09:
// 40 тысяч корзин — 285 мкс на запрос). Проверяется отношением, а не
// абсолютом: тысяча новых источников при 32 тысячах корзин против той же
// тысячи сразу за порогом уборки.
func TestRateLimitSweepCostDoesNotGrowWithBucketCount(t *testing.T) {
	t.Skip("шаг 23: П4-09")
	clock := time.Unix(1_800_000_000, 0)
	l := newLimiter(func() time.Time { return clock })
	seq := 0
	add := func(n int) time.Duration {
		start := time.Now()
		for range n {
			seq++
			l.allow(rateKey{tenant: "t", class: RateSub, client: fmt.Sprintf("10.%d", seq)}, 1, 1)
		}
		return time.Since(start)
	}

	add(defaultSweepAt)
	small := add(1000)
	add(32_000 - l.size())
	large := add(1000)

	assert.Lessf(t, large, 8*small,
		"тысяча новых источников при %d корзинах обязана стоить сопоставимо с той же тысячей при пороге уборки: %s против %s",
		l.size(), large, small)
}

// twoTenants — два арендатора одного реестра, различимые по clientId.
func twoTenants(t *testing.T) (*tenant.Tenant, *tenant.Tenant) {
	t.Helper()
	reg := tenant.NewRegistry(
		tenant.Default{Key: testKey, Algo: "sha1", Limits: testLimits()},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-a", Key: testKey, ClientID: "portal-a", Enabled: true},
			{ID: "portal-b", Key: testKey, ClientID: "portal-b", Enabled: true},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")

	first, err := reg.Resolve(t.Context(), "portal-a", "")
	require.NoErrorf(t, err, "арендатор portal-a обязан резолвиться")
	second, err := reg.Resolve(t.Context(), "portal-b", "")
	require.NoErrorf(t, err, "арендатор portal-b обязан резолвиться")
	return first, second
}
