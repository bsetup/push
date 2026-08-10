package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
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

	log *slog.Logger
}

// NewStore открывает подключение и приводит схему к актуальной.
func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	db, err := Open(ctx, o.Driver, o.DSN)
	if err != nil {
		return nil, err
	}
	if len(db.d.storeSchema) == 0 {
		_ = db.Close()
		return nil, fmt.Errorf(
			"sqldb: историю сообщений на диалекте %s ведёт отдельный драйвер store.driver = %q", db.d.name, db.d.name)
	}
	if err := migrate(ctx, db, db.d.storeSchema); err != nil {
		_ = db.Close()
		return nil, err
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
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта: у пула это и проверка
// живого соединения, и попытка открыть новое, если свободных нет.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// errNoCounter — строки счётчика арендатора ещё нет. Ошибка внутренняя: её
// видит только NextID, и означает она «заведи строку и повтори».
var errNoCounter = errors.New("строки счётчика нет")

// bumpStatement — приращение счётчика арендатора. max(last_sec, часы) — защита
// от перевода часов назад: секундная часть замирает на предыдущем максимуме, а
// монотонность держит счётчик (ADR-0002, FR-32). COALESCE выбирает часы: NULL
// в аргументе означает «возьми свои», и тогда время приходит от сервера СУБД,
// одного на весь кластер.
func (s *Store) bumpStatement() string {
	return `UPDATE counters SET last_sec = ` + s.d.greatest + `(last_sec, COALESCE(?, ` + s.d.clock + `)),
		counter = counter + 1 WHERE tenant = ?`
}

// NextID выдаёт очередной идентификатор арендатора (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	sec, counter, err := s.bumpCounter(ctx, tenant)
	if errors.Is(err, errNoCounter) {
		// Первое сообщение арендатора: строка счётчика заводится нулями и тут
		// же приращается. Гонка двух процессов на этом месте безопасна —
		// вставка пропускается, если строку успел завести сосед, а секунду и
		// счётчик всё равно выдаёт приращение.
		if err = s.createCounter(ctx, tenant); err != nil {
			return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		sec, counter, err = s.bumpCounter(ctx, tenant)
	}
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	if counter < 0 {
		return protocol.MessageID{}, fmt.Errorf("счётчик арендатора %q испорчен: %d", tenant, counter)
	}

	id, err := protocol.NewMessageID(time.Unix(sec, 0), uint64(counter))
	if err != nil {
		// Счётчик арендатора исчерпан. Испорченный mid хуже отказа: он сломал
		// бы докачку у всех клиентов арендатора разом, поэтому отказываем
		// явно и счётчик не откатываем — следующая попытка обязана упереться
		// в тот же предел.
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return id, nil
}

// bumpCounter приращает счётчик и отдаёт выданную пару. Диалект с RETURNING
// делает это одним выражением, поэтому оно атомарно само по себе; остальным
// нужна транзакция: строку держит блокировка UPDATE до фиксации, и чтение
// внутри той же транзакции видит именно своё приращение, а не чужое.
func (s *Store) bumpCounter(ctx context.Context, tenant string) (sec, counter int64, err error) {
	if s.d.returning {
		err = s.db.QueryRowContext(ctx,
			s.d.bind(s.bumpStatement()+` RETURNING last_sec, counter`), s.midSecond(), tenant,
		).Scan(&sec, &counter)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, errNoCounter
		}
		if err != nil {
			return 0, 0, err
		}
		return sec, counter, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.bind(s.bumpStatement()), s.midSecond(), tenant)
	if err != nil {
		return 0, 0, err
	}
	// Счётчик растёт на каждой выдаче, поэтому «ни одной затронутой строки»
	// означает ровно одно: строки ещё нет.
	switch affected, affErr := res.RowsAffected(); {
	case affErr != nil:
		return 0, 0, affErr
	case affected == 0:
		return 0, 0, errNoCounter
	}

	if err = tx.QueryRowContext(ctx,
		s.d.bind(`SELECT last_sec, counter FROM counters WHERE tenant = ?`), tenant,
	).Scan(&sec, &counter); err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return sec, counter, nil
}

// createCounter заводит строку счётчика нулями.
func (s *Store) createCounter(ctx context.Context, tenant string) error {
	_, err := s.db.ExecContext(ctx,
		s.d.bind(`INSERT INTO counters (tenant, last_sec, counter) VALUES (?, 0, 0)`+s.d.ignore("tenant")), tenant)
	return err
}

// Append сохраняет тело и ссылки на него одной транзакцией: индекс без тела
// или тело без индекса были бы наполовину записанной публикацией.
func (s *Store) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	if msg == nil {
		return errors.New("сообщение не задано")
	}
	// Два тихих выхода, воспроизводящих оригинал: эфемерное сообщение
	// (expiry = 0, FR-28) и публикация без получателей не пишут ничего и не
	// считаются ошибкой.
	if msg.GetExpiry() == 0 || len(rcpt) == 0 {
		return nil
	}

	id, err := protocol.MessageIDFromBytes(msg.GetId())
	if err != nil {
		return fmt.Errorf("сообщение пришло без выданного mid: %w", err)
	}
	keys, err := indexKeys(rcpt)
	if err != nil {
		return err
	}

	msg = clampExpiry(msg, s.messageTTLSeconds)
	body, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("кодирование сообщения %s: %w", id, err)
	}
	// Срок жизни отсчитывается от времени, зашитого в mid: это часы
	// хранилища, единственные, по которым согласованы и порядок, и горизонты
	// сборщика мусора (ADR-0002).
	expiresAt := id.Created().Add(time.Duration(msg.GetExpiry()) * time.Second).Unix()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	// Повторная запись того же mid ничего не меняет: mid выдан этому и только
	// этому сообщению, поэтому «уже есть» означает «то же самое тело».
	if _, err := tx.ExecContext(ctx,
		s.d.bind(`INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)`+s.d.ignore("tenant")),
		tenant, id.String(), body, expiresAt,
	); err != nil {
		return fmt.Errorf("запись тела сообщения %s: %w", id, err)
	}
	for _, k := range keys {
		// Та же семантика множества, что у ZADD оригинала: повторная запись
		// того же mid не создаёт второй ссылки.
		if _, err := tx.ExecContext(ctx,
			s.d.bind(`INSERT INTO channel_index (tenant, public, channel, mid) VALUES (?, ?, ?, ?)`+
				s.d.ignore("tenant")),
			tenant, k.publicFlag(), k.channel, id.String(),
		); err != nil {
			return fmt.Errorf("запись ссылки на сообщение %s в канал %s: %w", id, k.channel, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("фиксация записи сообщения %s: %w", id, err)
	}
	return nil
}

// indexKey — ключ индекса канала в том виде, в каком он ложится в таблицу.
type indexKey struct {
	public  bool
	channel string
}

// publicFlag — признак пространства в том виде, в каком он лежит в колонке:
// целым, а не булевым, потому что булев тип есть не во всех трёх диалектах.
func (k indexKey) publicFlag() int {
	if k.public {
		return 1
	}
	return 0
}

// indexKeys раскладывает получателей по ключам индекса: приватный ключ — если
// приватная часть есть, публичный — если объявлен публичный псевдоним. Ref без
// единого идентификатора — ошибка вызывающего кода, а не пустая работа.
func indexKeys(rcpt []channel.Ref) ([]indexKey, error) {
	keys := make([]indexKey, 0, len(rcpt))
	for i, r := range rcpt {
		if r.Private.IsZero() && !r.HasPublic {
			return nil, fmt.Errorf("получатель №%d не адресует ни одного канала", i+1)
		}
		if !r.Private.IsZero() {
			keys = append(keys, indexKey{channel: r.Private.Hex()})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, channel: r.Public.Hex()})
		}
	}
	return keys, nil
}

// ttlSeconds переводит горизонт в единицы поля expiry — uint32 секунд.
// Обе границы отобраны явно: длительность шире uint32 по обе стороны, а
// молчаливое переполнение дало бы потолок в несколько секунд вместо суток.
func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}

// clampExpiry ограничивает срок жизни сообщения потолком message_ttl (FR-29).
// Ограниченное значение попадает и в хранимое тело: выдача обязана совпадать с
// тем, что хранилище на самом деле удержит. Исходное сообщение при этом не
// меняется — оно принадлежит вызывающему коду и уходит живым подписчикам.
func clampExpiry(msg *pb.OutgoingMessage, ceiling uint32) *pb.OutgoingMessage {
	if msg.GetExpiry() <= ceiling {
		return msg
	}
	clamped, _ := proto.Clone(msg).(*pb.OutgoingMessage)
	clamped.Expiry = ceiling
	return clamped
}
