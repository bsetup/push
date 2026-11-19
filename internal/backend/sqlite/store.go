package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

const (
	// maxPerKey и maxTotal — пределы докачки на ключ индекса и суммарно
	// (FR-30, контракт push.Store.Since). Каждый драйвер объявляет их у себя,
	// совпадение держит общий контрактный набор (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// Options означает «не задано», как в memory.defaultTTL.
	defaultTTL = 24 * time.Hour
)

// Options — параметры драйвера. Now подменяет часы: mid берёт секунды у часов
// хранилища (ADR-0002), а база живёт внутри процесса, поэтому часы процесса
// служат часами файла базы.
type Options struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration

	// OpTimeout и MaxOpenConns — store.op_timeout и store.max_open_conns.
	// Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// ReadOnly открывает существующую базу только на чтение — для inspect
	// (ADR-0041): без создания файла и каталога, без миграции и пробной
	// записи.
	ReadOnly bool

	Now    func() time.Time
	Logger *slog.Logger
}

// Store — история сообщений в файле SQLite.
type Store struct {
	db   *sql.DB
	pool Pool
	// writer — очередь записи процесса: одна запись в файл за раз.
	// Обработчик занятости SQLite несправедлив: ждущее соединение спит с
	// растущей паузой, а соседи по пулу тем временем перехватывают блокировку
	// снова и снова, и запись голодала бы до busy_timeout. Канал отдаёт
	// очередь в порядке прихода и ждёт не дольше срока операции.
	writer            chan struct{}
	now               func() time.Time
	messageTTL        time.Duration
	channelTTL        time.Duration
	messageTTLSeconds uint32
	log               *slog.Logger

	// gcPortion — строк в порции сборщика мусора; gcPause — шов теста между
	// порциями (gc.go). В работе — defaultGCPortion и nil.
	gcPortion int
	gcPause   func()
}

// NewStore открывает файл базы, приводит схему к актуальной и проверяет, что
// с файлом можно работать: пробной записью и, у небольшой базы, quick_check.
// Файл только для чтения или с испорченными страницами — отказ при старте, а
// не процесс, который отвечает на /readyz и теряет каждую публикацию.
// Недоступности, от которой процесс стоило бы ждать, у локального файла не
// бывает: любой отказ здесь — неработоспособная конфигурация (ADR-0035).
//
// С o.ReadOnly база только читается (ADR-0041): существующий файл, схема
// нужной версии, никаких изменений ни в файле, ни рядом с ним.
func NewStore(ctx context.Context, dsn string, o Options) (*Store, error) {
	check, dsn, err := integrityMode(dsn)
	if err != nil {
		return nil, err
	}
	pool := Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns}
	var db *sql.DB
	if o.ReadOnly {
		if db, err = OpenReadOnly(ctx, dsn, pool); err != nil {
			return nil, err
		}
		err = CheckVersion(ctx, db, componentStore, storeSteps)
	} else {
		if db, err = Open(ctx, dsn, pool); err != nil {
			return nil, err
		}
		err = prepare(ctx, db, dsn, check, o.Logger)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &Store{
		db:         db,
		writer:     make(chan struct{}, 1),
		pool:       pool.withDefaults(),
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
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
	s.gcPortion = defaultGCPortion
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта. Он обращается к самой
// базе: иначе отобранный файл остался бы «доступным» (NFR-17).
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	return s.db.PingContext(ctx)
}

// op ограничивает одну операцию порта сроком store.op_timeout.
func (s *Store) op(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.pool.OpTimeout)
}

// write занимает очередь записи процесса на время одной записи: отказ — срок
// операции вышел раньше, чем подошла очередь. Освобождает очередь
// возвращённая функция.
func (s *Store) write(ctx context.Context) (func(), error) {
	select {
	case s.writer <- struct{}{}:
		return func() { <-s.writer }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("очередь записи в файл базы: %w", ctx.Err())
	}
}
