package push

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// RateClass — класс маршрута для ограничителя частоты. Классов два, и пороги у
// них раздельные не случайно: /pub/ принимает доверенный внутренний трафик
// PHP-модуля, а /sub/, /subws/ и /rest/ обращены к браузеру — уместные частоты
// у них разные (ADR-0018, docs/configuration.md §5).
type RateClass int

const (
	// RatePub — маршрут публикации (paths.pub).
	RatePub RateClass = iota
	// RateSub — маршруты, обращённые к браузеру (paths.sub, paths.subws, paths.rest).
	RateSub
)

func (c RateClass) String() string {
	if c == RatePub {
		return "pub"
	}
	return "sub"
}

// defaultSweepAt — сколько корзин накапливается до уборки. Ключа конфигурации
// у порога нет: он не про политику, а про память процесса, и наблюдаемого
// поведения не меняет — уборка выносит только те корзины, удаление которых ни
// на что не влияет (см. sweep).
const defaultSweepAt = 1024

// rateKey — за чем считается частота: пара (арендатор, источник) в пределах
// класса маршрута. Арендатор входит в ключ по той же причине, что и в ключ
// реестра соединений: одинаковый адрес у двух порталов — два разных счёта
// (FR-43, FR-44).
type rateKey struct {
	tenant string
	class  RateClass
	client string
}

// bucket — token bucket одного ключа. Токены дробные: восполнение считается
// от прошедшего времени, а не тикером, — иначе на каждую пару (арендатор,
// адрес) приходилась бы горутина.
type bucket struct {
	tokens float64
	at     time.Time

	// fullAt — момент, когда корзина восполнится до края. Хранится ради
	// уборки: по нему видно, что корзина стала неотличима от новой, и её
	// хранение — чистый рост памяти.
	fullAt time.Time
}

// limiter — реестр корзин процесса.
type limiter struct {
	now func() time.Time

	// sweepAt вынесен полем ради тестов: проверять уборку на боевом пороге
	// означало бы заводить тысячу корзин ради одного утверждения.
	sweepAt int

	mu      sync.Mutex
	buckets map[rateKey]*bucket

	// next — порог следующей уборки: не меньше sweepAt и вдвое больше корзин,
	// переживших прошлую (П4-09). Иначе при потоке новых источников, ни один
	// из которых не успел восполниться, каждый новый ключ платил бы проход по
	// всему реестру под общей блокировкой; с удвоением цена уборки на ключ —
	// постоянная, как у роста среза.
	next int

	// sweeps — число проходов уборки; нужно тесту на её цену.
	sweeps int
}

func newLimiter(now func() time.Time) *limiter {
	if now == nil {
		now = time.Now
	}
	return &limiter{now: now, sweepAt: defaultSweepAt, buckets: map[rateKey]*bucket{}}
}

// allow списывает токен ключа k и сообщает, пропущен ли запрос. Порог rps в
// ноль означает «не задано», а не «ноль запросов в секунду»: класс с незаданным
// порогом не ограничивается вовсе.
func (l *limiter) allow(k rateKey, rps, burst int) bool {
	if rps <= 0 {
		return true
	}
	if burst <= 0 {
		// Корзина нулевой ёмкости отклоняла бы всё, и включение ограничителя
		// одним лишь rps отключало бы портал целиком. Секундная норма — то
		// значение, которое эксплуатант и подразумевает, задав только rps.
		burst = rps
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[k]
	switch {
	case ok:
		b.tokens = math.Min(float64(burst), b.tokens+now.Sub(b.at).Seconds()*float64(rps))
	default:
		if len(l.buckets) >= max(l.sweepAt, l.next) {
			l.sweep(now)
			l.next = 2 * len(l.buckets)
		}
		b = &bucket{tokens: float64(burst)}
		l.buckets[k] = b
	}

	allowed := b.tokens >= 1
	if allowed {
		b.tokens--
	}
	b.at = now
	// Секунд до края — ровно недостающие токены, делённые на скорость.
	b.fullAt = now.Add(time.Duration((float64(burst) - b.tokens) / float64(rps) * float64(time.Second)))
	return allowed
}

// sweep выносит корзины, восполнившиеся до края. Такая корзина неотличима от
// той, которую заведут заново на следующем запросе, поэтому уборка не меняет
// ни одного решения ограничителя — она только освобождает память.
// Вызывается под уже взятой блокировкой.
func (l *limiter) sweep(now time.Time) {
	l.sweeps++
	for k, b := range l.buckets {
		if !now.Before(b.fullAt) {
			delete(l.buckets, k)
		}
	}
}

// sweepCount — число проходов уборки.
func (l *limiter) sweepCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sweeps
}

// size — число живых корзин. Нужно тесту на рост памяти: наблюдать его снаружи
// нечем, а необнаруженная утечка проявилась бы только на боевой нагрузке.
func (l *limiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// Allow — пропустить ли очередной запрос источника client арендатора tn на
// маршруте класса class (FR-36). Отказ несёт код 4029 → HTTP 429.
//
// Ограничитель по умолчанию выключен (ADR-0018): у оригинала одноимённая
// настройка объявлена, но кодом не читается, и включение защиты в момент
// миграции меняло бы принимаемый трафик без решения эксплуатанта.
func (c *Core) Allow(tn *tenant.Tenant, class RateClass, client string) error {
	if tn == nil {
		return errors.New("арендатор запроса не определён")
	}

	limits := c.limitsOf(tn)
	if !limits.RateLimitEnabled {
		return nil
	}

	rps, burst := rateThresholds(limits, class)
	if c.limiter.allow(rateKey{tenant: tn.ID, class: class, client: client}, rps, burst) {
		return nil
	}
	return fmt.Errorf("%w: арендатор %q, источник %s, маршрут %s", ErrTooManyRequests, tn.ID, client, class)
}

// rateThresholds — пороги класса маршрута.
func rateThresholds(l config.Limits, class RateClass) (rps, burst int) {
	if class == RatePub {
		return l.RateLimitPubRPS, l.RateLimitPubBurst
	}
	return l.RateLimitSubRPS, l.RateLimitSubBurst
}
