// Package redis — драйверы портов Store, Bus и Presence поверх Redis. Пакет
// называется так же, как библиотека github.com/redis/go-redis/v9, поэтому она
// импортируется под именем goredis: имя каталога задано раскладкой
// backend-драйверов (docs/development/layout.md §3).
package redis

import (
	"context"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/config"
)

// defaultKeyPrefix — общее пространство имён ключей, с потоком шины
// bspush:{bus} (ADR-0080). KeyPrefix драйверам никто не задаёт, поэтому
// установки на одном сервере Redis разводит номер базы из DSN: поток шины —
// тоже ключ. В Redis Cluster база одна, и кластер — под одну установку
// (ADR-0082).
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

// newClient открывает клиента по строке подключения: одного узла, мастера за
// Sentinel (ADR-0081) или Redis Cluster (ADR-0082). Клиент Cluster —
// *goredis.ClusterClient, остальные — *goredis.Client, и драйверы держат их
// общим интерфейсом UniversalClient. Адрес разбирает
// config.ParseRedisAddress — тот же разбор, которым его проверяют config и
// reload, и отказ адреса — тот же, что у проверки, без цитаты адреса
// (NFR-22). Соединение не проверяется:
// недоступный Redis — деградация, а не неработоспособная конфигурация
// (site/content/docs/architecture/failures.md §9), и старт процесса из-за него не падает. check —
// проверка политики вытеснения на каждом новом соединении (policy.go); nil —
// политика владельцу клиента безразлична. У Cluster пул, сроки и проверка
// политики — у клиента каждого узла: go-redis раздаёт им опции кластера.
func newClient(dsn string, p pool, check *policyCheck) (goredis.UniversalClient, error) {
	useProcessLog()
	addr, err := config.ParseRedisAddress(dsn)
	if err != nil {
		return nil, err
	}
	if opt := addr.Cluster; opt != nil {
		p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
		if check != nil {
			opt.OnConnect = check.onConnect
		}
		return goredis.NewClusterClient(opt), nil
	}
	if opt := addr.Failover; opt != nil {
		p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
		if check != nil {
			opt.OnConnect = check.onConnect
		}
		return goredis.NewFailoverClient(opt), nil
	}
	opt := addr.Node
	p.tune(&opt.PoolSize, &opt.MaxActiveConns, &opt.PipelinePoolSize, &opt.ReadTimeout, &opt.ContextTimeoutEnabled)
	if check != nil {
		opt.OnConnect = check.onConnect
	}
	return goredis.NewClient(opt), nil
}

// tune ставит клиенту размер пула и сроки соединения — одним правилом у
// одного узла, Sentinel и Cluster: у опций go-redis поля одноимённые, но типы
// опций разные. У Cluster пул — на каждый узел.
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

// prefixOr подставляет умолчание пространства имён.
func prefixOr(prefix string) string {
	if prefix == "" {
		return defaultKeyPrefix
	}
	return prefix
}
