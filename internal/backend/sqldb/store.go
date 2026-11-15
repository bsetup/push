package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

const (
	// maxPerKey и maxTotal — пределы докачки (FR-30): не более ста сообщений
	// на ключ индекса и не более двухсот суммарно. В оригинале оба зашиты в
	// код, и у нас они тоже не настраиваются. Числа принадлежат контракту
	// порта, а не драйверу: каждая реализация объявляет их у себя, а
	// совпадение держит общий контрактный набор тестов (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// Options означает «не задано»: горизонт в ноль секунд протухал бы всё
	// сразу.
	defaultTTL = 24 * time.Hour
)

// StoreOptions — параметры драйвера истории сообщений. Собираются в DI-корне
// (internal/app).
type StoreOptions struct {
	// Driver — имя диалекта: mysql или postgres. Определять его по строке
	// подключения здесь нечего: в конфигурации он назван прямо, и адрес
	// postgres при store.driver = "mysql" обязан дать отказ, а не молча
	// открыть другую СУБД.
	Driver string
	DSN    string

	MessageTTL time.Duration
	ChannelTTL time.Duration

	// OpTimeout и MaxOpenConns — store.op_timeout и store.max_open_conns:
	// срок одной операции и предел пула соединений с СУБД. Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// ReadOnly — хранилище только на чтение (inspect, ADR-0041).
	ReadOnly bool

	// Now подменяет часы хранилища. В бою поле пусто: секунду для mid выдаёт
	// сама СУБД внутри атомарной операции (ADR-0002), а протухание и горизонты
	// сборщика мусора считаются по часам процесса. Задаётся только там, где
	// временем нужно управлять, — в контрактном наборе.
	Now func() time.Time

	Logger *slog.Logger
}

// Store — история сообщений в SQL-СУБД.
type Store struct {
	db *DB
	d  *dialect

	messageTTL time.Duration
	channelTTL time.Duration
	// messageTTLSeconds — тот же потолок в единицах поля expiry сообщения:
	// клампинг сравнивает uint32 с uint32 и не переводит длительности на
	// каждой публикации.
	messageTTLSeconds uint32

	now func() time.Time
	// midSecond — секунда для выдачи mid или NULL, если часы не подменены:
	// тогда её подставит сама СУБД. Отдельно от now потому, что источники у них
	// разные — порядок mid обязан быть общим для кластера, а протухание
	// считается локально.
	midSecond func() sql.NullInt64

	log  *slog.Logger
	gate gate

	// gcHold — шов теста: зовётся внутри каждой транзакции сборщика мусора
	// перед фиксацией, чтобы держать её открытой и смотреть на блокировки.
	gcHold func(stage, channel string)

	// gcPause — шов теста: зовётся между выборкой молчащих каналов из
	// реестра и их удалением, с идентификаторами выборки.
	gcPause func(channels []string)

	// commitFault — шов теста: зовётся в транзакции партии после записи тел
	// и после реестра активности; ошибка обрывает партию посередине.
	commitFault func(stage string) error
}

// NewStore открывает подключение и приводит схему к актуальной.
func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	db, err := openPool(
		ctx,
		o.Driver,
		o.DSN,
		Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns, ReadOnly: o.ReadOnly},
	)
	if err != nil {
		return nil, err
	}
	if len(db.d.storeSteps) == 0 {
		_ = db.Close()
		return nil, fmt.Errorf(
			"sqldb: историю сообщений на диалекте %s ведёт отдельный драйвер store.driver = %q", db.d.name, db.d.name)
	}

	s := &Store{
		db:         db,
		d:          db.d,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() sql.NullInt64 { return sql.NullInt64{} },
		log:        o.Logger,
	}
	if o.Now != nil {
		s.midSecond = func() sql.NullInt64 { return sql.NullInt64{Int64: o.Now().Unix(), Valid: true} }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	s.gate.prepare = prepareDB(db, componentStore, db.d.storeSteps, s.log)
	if err := s.gate.start(ctx, "хранилище", s.log); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта: у пула это и проверка
// живого соединения, и попытка открыть новое, если свободных нет.
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return s.db.PingContext(ctx)
}

// begin открывает одну операцию порта: срок store.op_timeout и готовность
// драйвера — связь и схема, если они ещё не подтверждены (gate).
func (s *Store) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := s.db.op(ctx)
	if err := s.gate.pass(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}
