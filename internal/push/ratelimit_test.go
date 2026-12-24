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

const (
	clientA = "10.0.0.1"
	clientB = "10.0.0.2"
)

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

func rateLimits(pubRPS, pubBurst, subRPS, subBurst int) config.Limits {
	l := testLimits()
	l.RateLimitEnabled = true
	l.RateLimitPubRPS, l.RateLimitPubBurst = pubRPS, pubBurst
	l.RateLimitSubRPS, l.RateLimitSubBurst = subRPS, subBurst
	return l
}

func allowed(t *testing.T, core *Core, tn *tenant.Tenant, class RateClass, client string, attempts int) int {
	t.Helper()
	passed := 0
	for range attempts {
		if err := core.Allow(tn, class, client); err != nil {
			assert.Equalf(
				t,
				protocol.CodeTooManyConnections,
				codeOf(t, err),
				"отказ ограничителя частоты обязан нести код %d — тот же 4029 → HTTP 429, "+
					"что и у max_conn_per_channel (site/content/docs/configuration/params.md)",
				int(protocol.CodeTooManyConnections),
			)
			return passed
		}
		passed++
	}
	return passed
}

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

func TestRateLimitRefusesBeyondBurst(t *testing.T) {
	const burst = 3
	core := newCore(t, Options{Limits: rateLimits(5, burst, 5, burst), Now: newRateClock().Now})
	tn := testTenant(t)

	assert.Equalf(t, burst, allowed(t, core, tn, RatePub, clientA, burst+5),
		"всплеск в %d запросов обязан пройти целиком, а %d-й — получить отказ", burst, burst+1)
}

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

func TestRateLimitCountsClassesApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 1, 5, 3), Now: newRateClock().Now})
	tn := testTenant(t)

	require.Equalf(t, 1, allowed(t, core, tn, RatePub, clientA, 5), "порог pub — свой")

	assert.Equalf(t, 3, allowed(t, core, tn, RateSub, clientA, 5),
		"исчерпание корзины pub не должно отражаться на sub: пороги и счёт у классов раздельные")
}

func TestRateLimitCountsClientsApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 2, 5, 2), Now: newRateClock().Now})
	tn := testTenant(t)

	require.Equalf(t, 2, allowed(t, core, tn, RatePub, clientA, 5), "корзина клиента %s обязана исчерпаться", clientA)

	assert.Equalf(t, 2, allowed(t, core, tn, RatePub, clientB, 5),
		"клиент %s не должен расплачиваться за всплеск клиента %s", clientB, clientA)
}

func TestRateLimitCountsTenantsApart(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(5, 2, 5, 2), Now: newRateClock().Now})
	first, second := twoTenants(t)

	require.Equalf(t, 2, allowed(t, core, first, RatePub, clientA, 5), "корзина арендатора %q исчерпана", first.ID)

	assert.Equalf(t, 2, allowed(t, core, second, RatePub, clientA, 5),
		"арендатор %q не должен расплачиваться за всплеск арендатора %q", second.ID, first.ID)
}

func TestRateLimitThresholdsComeFromTenant(t *testing.T) {
	tight := testLimits()
	tight.RateLimitPubBurst = 1
	reg := tenant.NewRegistry(
		tenant.Default{Algo: "sha1"},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-tight", Key: testKey, Enabled: true, Limits: tight},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), tenant.Selector{})
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	core := newCore(t, Options{Limits: rateLimits(5, 4, 5, 4), Now: newRateClock().Now})

	assert.Equalf(t, tight.RateLimitPubBurst, allowed(t, core, tn, RatePub, clientA, 6),
		"burst арендатора (%d) обязан действовать вместо общего (%d)", tight.RateLimitPubBurst, 4)
}

func TestRateLimitEnabledByTenantAlone(t *testing.T) {
	own := testLimits()
	own.RateLimitEnabled = true
	own.RateLimitPubRPS, own.RateLimitPubBurst = 5, 2
	reg := tenant.NewRegistry(
		tenant.Default{Algo: "sha1"},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-guarded", Key: testKey, Enabled: true, Limits: own},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), tenant.Selector{})
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	core := newCore(t, Options{Limits: testLimits(), Now: newRateClock().Now})

	assert.Equalf(t, own.RateLimitPubBurst, allowed(t, core, tn, RatePub, clientA, 6),
		"арендатор обязан уметь включить ограничитель себе при общем rate_limit_enabled = false")
}

func TestRateLimitWithoutThresholdLimitsNothing(t *testing.T) {
	core := newCore(t, Options{Limits: rateLimits(0, 0, 5, 1), Now: newRateClock().Now})
	tn := testTenant(t)

	const attempts = 500
	assert.Equalf(t, attempts, allowed(t, core, tn, RatePub, clientA, attempts),
		"rate_limit_pub_rps = 0 — порог не задан, ограничивать нечем")
	assert.Equalf(t, 1, allowed(t, core, tn, RateSub, clientA, attempts),
		"незаданный порог одного класса не отменяет заданный порог другого")
}

func TestRateLimitBurstDefaultsToRPS(t *testing.T) {
	const rps = 3
	core := newCore(t, Options{Limits: rateLimits(rps, 0, rps, 0), Now: newRateClock().Now})
	tn := testTenant(t)

	assert.Equalf(t, rps, allowed(t, core, tn, RatePub, clientA, rps+3),
		"при незаданном burst ёмкость корзины — секундная норма rps = %d, а не ноль", rps)
}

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

	for i := range sweepAt {
		require.Truef(t, l.allow(rateKey{tenant: "portal-a", client: fmt.Sprintf("10.0.4.%d", i)}, rps, burst),
			"первый запрос клиента №%d обязан проходить", i)
	}

	assert.Falsef(t, l.allow(spent, rps, burst),
		"исчерпанная корзина обязана пережить уборку: выносится только восполнившаяся до края")
}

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

func TestRateLimitSweepCostDoesNotGrowWithBucketCount(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	l := newLimiter(func() time.Time { return clock })

	const sources = 32_000
	for i := range sources {
		l.allow(rateKey{tenant: "t", class: RateSub, client: fmt.Sprintf("10.%d", i)}, 1, 1)
	}

	require.Equalf(t, sources, l.size(), "ни одна корзина не восполнилась — уборке выносить нечего")
	assert.LessOrEqualf(t, l.sweepCount(), 10,
		"на %d новых источников проходов уборки — единицы, а не по проходу на каждый: %d", sources, l.sweepCount())
}

func twoTenants(t *testing.T) (*tenant.Tenant, *tenant.Tenant) {
	t.Helper()
	reg := tenant.NewRegistry(
		tenant.Default{Algo: "sha1"},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-a", Key: testKey, ClientID: "portal-a", Enabled: true, PublishAuth: config.PublishAuthNetwork},
			{ID: "portal-b", Key: testKey, ClientID: "portal-b", Enabled: true, PublishAuth: config.PublishAuthNetwork},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")

	first, err := reg.Resolve(t.Context(), tenant.Selector{ClientID: "portal-a"})
	require.NoErrorf(t, err, "арендатор portal-a обязан резолвиться")
	second, err := reg.Resolve(t.Context(), tenant.Selector{ClientID: "portal-b"})
	require.NoErrorf(t, err, "арендатор portal-b обязан резолвиться")
	return first, second
}
