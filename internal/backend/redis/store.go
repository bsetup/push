package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	goredis "github.com/redis/go-redis/v9"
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

	// defaultStoreTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// опциях означает «не задано»: горизонт в ноль секунд протухал бы всё
	// сразу.
	defaultStoreTTL = 24 * time.Hour

	// serverClock — значение аргумента скрипта выдачи mid, означающее «секунду
	// возьми у сервера». Часы вызывающего инстанса для этого не годятся
	// (ADR-0002), и подменяются они только контрактным набором.
	serverClock = -1
)

// StoreOptions — параметры драйвера истории сообщений. Собираются в DI-корне
// (internal/app).
type StoreOptions struct {
	DSN       string
	KeyPrefix string

	MessageTTL time.Duration
	ChannelTTL time.Duration

	// Now подменяет часы хранилища. В бою поле пусто: секунду для mid выдаёт
	// сам Redis внутри атомарной операции (ADR-0002), а протухание и горизонты
	// сборщика мусора считаются по часам процесса. Задаётся только там, где
	// временем нужно управлять, — в контрактном наборе.
	Now func() time.Time

	Logger *slog.Logger
}

// Store — история сообщений в Redis: общее состояние кластера, а не одного
// процесса (docs/architecture.md §3). Раскладка ключей своя, а не перенесённая
// из оригинала: совместимость по хранилищу сознательно не поддерживается
// (ADR-0001).
//
// Жив ли ключ, решают часы драйвера по сроку, записанному рядом со значением,
// а TTL самого ключа — уборщик: он убирает то, до чего не дошёл сборщик
// мусора. Тот же порядок, что у меток присутствия, и по той же причине —
// правило одно на все драйверы порта, включая те, у которых собственного TTL
// нет вовсе (sqldb).
type Store struct {
	client *goredis.Client
	prefix string

	messageTTL time.Duration
	channelTTL time.Duration
	// messageTTLSeconds — тот же потолок в единицах поля expiry сообщения:
	// клампинг сравнивает uint32 с uint32 и не переводит длительности на
	// каждой публикации.
	messageTTLSeconds uint32

	now func() time.Time
	// midSecond — секунда для выдачи mid или serverClock, если часы не
	// подменены. Отдельно от now потому, что источники у них разные: порядок
	// mid обязан быть общим для кластера, а протухание считается локально.
	midSecond func() int64

	log *slog.Logger
}

func NewStore(o StoreOptions) (*Store, error) {
	client, err := newClient(o.DSN)
	if err != nil {
		return nil, err
	}

	s := &Store{
		client:     client,
		prefix:     prefixOr(o.KeyPrefix),
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() int64 { return serverClock },
		log:        o.Logger,
	}
	if o.Now != nil {
		s.midSecond = func() int64 { return o.Now().Unix() }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultStoreTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultStoreTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	return s, nil
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// хранилище, не зная, есть ли за ним соединение.
func (s *Store) Close() error { return s.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта.
func (s *Store) Ping(ctx context.Context) error { return s.client.Ping(ctx).Err() }

// nextIDScript — вся выдача mid одним скриптом, поэтому она атомарна: Redis
// исполняет EVAL целиком, не перемежая его другими командами. Секунду скрипт
// берёт у сервера (redis.call('TIME')), а не у вызывающего инстанса — так
// расхождение часов в кластере не нарушает порядок mid (ADR-0002); подменённые
// часы приходят аргументом и нужны только контрактному набору.
//
// Сравнение с записанной секундой — та самая защита от перевода часов назад:
// секундная часть замирает на предыдущем максимуме, а монотонность держит
// счётчик (FR-32). Срока у ключа счётчика нет сознательно: протухни он —
// счётчик начался бы заново, и выданные клиентам курсоры оказались бы в
// будущем относительно новых mid.
var nextIDScript = goredis.NewScript(`
	local now = tonumber(ARGV[1])
	if now < 0 then
		now = tonumber(redis.call('TIME')[1])
	end
	local last = tonumber(redis.call('HGET', KEYS[1], 's'))
	if last ~= nil and last > now then
		now = last
	end
	local counter = redis.call('HINCRBY', KEYS[1], 'n', 1)
	redis.call('HSET', KEYS[1], 's', now)
	return {now, counter}
`)

// NextID выдаёт очередной идентификатор арендатора (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	raw, err := nextIDScript.Run(ctx, s.client, []string{s.counterKey(tenant)}, s.midSecond()).Result()
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	sec, counter, err := scriptPair(raw)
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

// scriptPair разбирает ответ скрипта — пару целых. Форма ответа Lua приходит
// нетипизированной, и молча принять от неё что угодно значило бы выдать mid из
// нулей.
func scriptPair(raw any) (first, second int64, err error) {
	pair, ok := raw.([]any)
	if !ok || len(pair) != 2 {
		return 0, 0, fmt.Errorf("скрипт вернул %T вместо пары чисел", raw)
	}
	first, ok = pair[0].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул секунду как %T", pair[0])
	}
	second, ok = pair[1].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул счётчик как %T", pair[1])
	}
	return first, second, nil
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
	expiresAt := id.Created().Add(time.Duration(msg.GetExpiry()) * time.Second)
	now := s.now()

	bodyKey := s.bodyKey(tenant, id.String())
	pipe := s.client.TxPipeline()
	pipe.Set(ctx, bodyKey, body, janitorTTL(expiresAt.Sub(now)))
	// Реестр тел ведётся сроком в счёте, а не поиском по образцу: сборщику
	// мусора нужно найти протухшее по своим часам, а не по часам Redis, и
	// SCAN по инстансу, общему с шиной и присутствием, обходил бы всё
	// пространство ключей на каждый проход.
	pipe.ZAdd(ctx, s.bodyRegistryKey(), goredis.Z{Score: float64(expiresAt.Unix()), Member: bodyKey})
	for _, k := range keys {
		indexKey := s.indexKey(tenant, k)
		// Множество, а не список: повторная запись того же mid не создаёт
		// второй ссылки — та же семантика, что у ZADD оригинала. Ранг у всех
		// членов нулевой, порядок задаёт сам mid, поэтому выборка идёт
		// лексикографически (ZREVRANGEBYLEX), как и у оригинала.
		pipe.ZAdd(ctx, indexKey, goredis.Z{Score: 0, Member: id.String()})
		// TTL индекса продлевается активностью (ADR-0008) — в отличие от
		// оригинала, который его не продлевал и раз в сутки терял историю
		// активного канала разом.
		pipe.Expire(ctx, indexKey, s.channelTTL)
		pipe.ZAdd(ctx, s.channelRegistryKey(), goredis.Z{Score: float64(now.Unix()), Member: indexKey})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("запись сообщения %s: %w", id, err)
	}
	return nil
}

// indexKey — ключ индекса канала в том виде, в каком он ложится в имя ключа
// Redis. Пространства приватных и публичных идентификаторов независимы: это
// channel:messages: и pubchannel:messages: оригинала, где одни и те же 16 байт
// дают разные ключи.
type indexKey struct {
	public bool
	id     channel.ID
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
			keys = append(keys, indexKey{id: r.Private})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, id: r.Public})
		}
	}
	return keys, nil
}

// counterKey — счётчик и последняя выданная секунда арендатора.
func (s *Store) counterKey(tenant string) string { return s.prefix + ":mid:" + tenant }

// bodyKey — тело одного сообщения. Арендатор стоит последним по той же
// причине, что и в ключе метки присутствия: всё перед ним фиксированной длины,
// поэтому идентификаторы арендаторов не могут склеиться в один ключ (FR-43).
func (s *Store) bodyKey(tenant, mid string) string {
	return s.prefix + ":msg:" + mid + ":" + tenant
}

// indexKey — индекс канала: ссылки на сообщения, адресованные ему.
func (s *Store) indexKey(tenant string, k indexKey) string {
	kind := privateMark
	if k.public {
		kind = publicMark
	}
	return s.prefix + ":idx:" + string(kind) + ":" + k.id.String() + ":" + tenant
}

// bodyRegistryKey — реестр тел для сборщика мусора: ключ тела со сроком в
// ранге.
func (s *Store) bodyRegistryKey() string { return s.prefix + ":gc:msg" }

// channelRegistryKey — реестр индексов каналов: ключ индекса со временем
// последней записи в ранге.
func (s *Store) channelRegistryKey() string { return s.prefix + ":gc:idx" }

// janitorTTL — срок ключа для уборщика Redis. Судит о протухании не он, а часы
// драйвера, поэтому точность здесь не нужна; нужна только гарантия, что ключ
// не переживёт процесс, который забыл про сборку мусора. Неположительный срок
// Redis не принимает вовсе, а сообщение, протухшее уже к моменту записи,
// хранилище всё равно обязано принять — его отфильтрует выдача.
func janitorTTL(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Second
	}
	return d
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
