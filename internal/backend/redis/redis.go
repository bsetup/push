// Package redis — драйверы портов Store, Bus и Presence поверх Redis. Пакет
// называется так же, как библиотека github.com/redis/go-redis/v9, поэтому она
// импортируется под именем goredis: имя каталога задано раскладкой
// backend-драйверов (docs/development.md §3).
package redis

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/config"
)

// defaultKeyPrefix — общее пространство имён ключей, с потоком шины
// bspush:{bus} (ADR-0080). KeyPrefix драйверам никто не задаёт, поэтому
// установки на одном сервере Redis разводит номер базы из DSN: поток шины —
// тоже ключ.
const defaultKeyPrefix = "bspush"

const (
	// defaultOpTimeout и defaultMaxOpenConns — умолчания ключей op_timeout и
	// max_open_conns секций порта, как в sqldb/connect.go. Ноль и отрицательное
	// значение означают «не задано»: нулевой срок отказывал бы каждой операции.
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// defaultReadTimeout — срок чтения go-redis по умолчанию (v9.23.0): нижняя
	// граница срока чтения соединения, когда адрес его не задаёт.
	defaultReadTimeout = 5 * time.Second
)

// pool — срок одной операции порта и размер пула соединений.
type pool struct {
	opTimeout    time.Duration
	maxOpenConns int
}

func newPool(opTimeout time.Duration, maxOpenConns int) pool {
	if opTimeout <= 0 {
		opTimeout = defaultOpTimeout
	}
	if maxOpenConns <= 0 {
		maxOpenConns = defaultMaxOpenConns
	}
	return pool{opTimeout: opTimeout, maxOpenConns: maxOpenConns}
}

// op ограничивает одну операцию порта сроком op_timeout. Замёрзший Redis без
// него держал бы операцию до ReadTimeout на каждую попытку, а повторов у
// go-redis по умолчанию три.
func (p pool) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, p.opTimeout)
}

// newClient открывает клиента по строке подключения: одного узла или мастера
// за Sentinel (redis_sentinel.go, ADR-0081). Соединение не проверяется:
// недоступный Redis — деградация, а не неработоспособная конфигурация
// (docs/architecture.md §9), и старт процесса из-за него не падает. Адрес,
// который не разбирается, — отказ сразу. check — проверка политики
// вытеснения на каждом новом соединении (policy.go); nil — политика
// владельцу клиента безразлична.
func newClient(dsn string, p pool, check *policyCheck) (*goredis.Client, error) {
	useProcessLog()
	if config.RedisSentinel(dsn) {
		opt, err := failoverOptions(dsn)
		if err != nil {
			return nil, err
		}
		p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
		if check != nil {
			opt.OnConnect = check.onConnect
		}
		return goredis.NewFailoverClient(opt), nil
	}
	opt, err := nodeOptions(dsn)
	if err != nil {
		return nil, err
	}
	p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
	if check != nil {
		opt.OnConnect = check.onConnect
	}
	return goredis.NewClient(opt), nil
}

// nodeOptions разбирает адрес одного узла: redis://, rediss:// или unix://.
func nodeOptions(dsn string) (*goredis.Options, error) {
	// «@» вне учётных данных — пароль, начатый «/», «?» или «#» (или цифрами
	// перед ними): url.Parse принимает такую строку, но хвост пароля вместе с
	// «@» и адресом становится путём, и go-redis цитирует его в отказе
	// (`invalid URL path: /<хвост>@…`, `invalid database number: "<хвост>@…"`).
	if u, perr := url.Parse(dsn); perr == nil && config.AtOutsideUserinfo(u) {
		return nil, errUnparsedDSN
	}
	if fault := config.RedisAddressFault(dsn); fault != "" {
		return nil, errors.New("адрес redis: " + fault)
	}
	opt, err := goredis.ParseURL(dsn)
	if err != nil {
		// Отказ url.Parse цитирует строку целиком, а его Err — её фрагмент
		// (`invalid URL escape "%zz"` — два символа пароля): ни то ни другое в
		// текст не попадает (NFR-22). Остальные отказы go-redis называют
		// схему, путь, номер базы или имя параметра; пароль в них попадал
		// только через «@» вне учётных данных, отсечённый выше.
		var unparsed *url.Error
		if errors.As(err, &unparsed) {
			return nil, errUnparsedDSN
		}
		return nil, fmt.Errorf("адрес redis не разобран: %w", err)
	}
	return opt, nil
}

// tune ставит клиенту размер пула и сроки соединения — одним правилом у
// одного узла и у Sentinel: у опций go-redis того и другого поля одноимённые,
// но типы опций разные.
//
// Размер пула задаёт max_open_conns, а не pool_size из адреса: у ключа
// конфигурации всегда есть значение, и второе место для одной настройки
// разъезжалось бы с первым. PoolSize у go-redis — не предел, а «обычный»
// размер: сверх него пул открывает новые соединения, пока не упрётся в
// MaxActiveConns. Конвейеры (Pipeline, TxPipeline) по умолчанию берут
// соединения из отдельного пула ещё на десять сверх предела — он
// отключается, и конвейеры идут через общий пул.
//
// Сроки чтения и записи из адреса (read_timeout, write_timeout) остаются в
// силе; без них срок чтения — не короче op_timeout (умолчание go-redis —
// defaultReadTimeout), а записи go-redis берёт равным ему. Срок чтения короче
// op_timeout обрывал бы ответ до срока операции, а скрипт партии go-redis не
// повторяет (ADR-0059): исход партии (push.ErrUncertain) был бы неизвестен при
// живом, но медленном Redis. Ноль — в адресе срока нет. Срок всей операции, с
// повторами, ограничивает контекст: без ContextTimeoutEnabled go-redis не
// переносит его на сокет, чтение ждёт свой ReadTimeout, повторы идут поверх,
// и операция переживает срок контекста на несколько секунд.
func (p pool) tune(size, active, pipeline *int, read *time.Duration, contextTimeout *bool) {
	*size, *active, *pipeline = p.maxOpenConns, p.maxOpenConns, -1
	if *read == 0 {
		*read = max(defaultReadTimeout, p.opTimeout)
	}
	*contextTimeout = true
}

// errUnparsedDSN — отказ разбора адреса redis. Текст постоянный: граница
// пароля в неразобранной строке неизвестна, и любая цитата из неё могла бы
// оказаться паролем (NFR-22).
var errUnparsedDSN = errors.New("адрес redis не разобран как URL; символы «/ ? # @ %» в пароле " +
	"записываются как %2F %3F %23 %40 %25")

// prefixOr подставляет умолчание пространства имён.
func prefixOr(prefix string) string {
	if prefix == "" {
		return defaultKeyPrefix
	}
	return prefix
}
