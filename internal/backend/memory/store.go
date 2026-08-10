// Package memory — драйверы портов поверх памяти процесса: Store, Presence и
// локальная шина (драйвер local) — та самая тройка, из которой собран пресет
// standalone (docs/architecture.md §3). Данные не переживают перезапуск — это
// осознанная плата за нулевые внешние зависимости.
package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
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
	// сразу, и такая опечатка в конфиге стоила бы истории целиком.
	defaultTTL = 24 * time.Hour
)

// StoreOptions — параметры драйвера Store. Часы вынесены полем потому, что состав mid
// завязан на время хранилища (ADR-0002), а проверить и протухание, и защиту
// от перевода часов назад можно только управляемыми часами.
type StoreOptions struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// Store — история сообщений в памяти процесса. Один мьютекс на всё хранилище:
// драйвер обслуживает пресет standalone, где конкуренция мала, а шардирование
// стоило бы сложности без выигрыша.
type Store struct {
	now        func() time.Time
	messageTTL time.Duration
	channelTTL time.Duration
	// messageTTLSeconds — тот же потолок в единицах поля expiry сообщения:
	// клампинг сравнивает uint32 с uint32 и не переводит длительности на
	// каждой публикации.
	messageTTLSeconds uint32
	log               *slog.Logger

	mu      sync.Mutex
	tenants map[string]*tenantData
}

// tenantData — всё состояние одного арендатора. Изоляция по tenant_id (FR-43)
// здесь буквальная: чужие данные лежат в другом объекте, и запрос до них не
// дотягивается даже при ошибке в ключе.
type tenantData struct {
	// lastSec — последняя выданная секунда: перевод часов назад не должен
	// давать mid меньше уже выданного (ADR-0002, FR-32).
	lastSec int64
	counter uint64
	msgs    map[protocol.MessageID]stored
	index   map[indexKey][]protocol.MessageID
}

// indexKey — ключ индекса канала. Пространства приватных и публичных
// идентификаторов независимы: это channel:messages: и pubchannel:messages:
// оригинала, где одни и те же 16 байт дают разные ключи.
type indexKey struct {
	public bool
	id     channel.ID
}

// stored — сообщение в том виде, в каком оно уходит на провод: закодированный
// protobuf, как и в оригинале. Хранение готового блоба, а не указателя на
// структуру, заодно отвязывает историю от того, что вызывающий код сделает с
// сообщением после Append.
type stored struct {
	body      []byte
	expiresAt time.Time
}

func NewStore(o StoreOptions) *Store {
	s := &Store{
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
		tenants:    map[string]*tenantData{},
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
	return s
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// хранилище, не зная, есть ли за ним файл или соединение.
func (s *Store) Close() error { return nil }

// Ping отвечает на вопрос /readyz о доступности порта. У хранилища в памяти
// недоступного состояния не бывает вовсе: за ним нет ни сети, ни файла.
func (s *Store) Ping(context.Context) error { return nil }

// NextID выдаёт идентификатор одной операцией под общим мьютексом: время и
// счётчик берутся вместе, иначе два вызова могли бы разъехаться по секундам и
// нарушить монотонность (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	if err := ctx.Err(); err != nil {
		return protocol.MessageID{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.tenantLocked(tenant)
	sec := s.now().Unix()
	if sec < td.lastSec {
		// Часы перевели назад: секундная часть замирает на предыдущем
		// максимуме, монотонность держит счётчик (FR-32).
		sec = td.lastSec
	}
	td.lastSec = sec
	td.counter++

	id, err := protocol.NewMessageID(time.Unix(sec, 0), td.counter)
	if err != nil {
		// Счётчик арендатора исчерпан. Испорченный mid хуже отказа: он
		// сломал бы докачку у всех клиентов арендатора разом, поэтому
		// отказываем явно и откатывать счётчик не пытаемся — следующая
		// попытка обязана упереться в тот же предел.
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return id, nil
}

// Append сохраняет сообщение и ссылки на него в индексах получателей.
// Идентификатор и время создания берутся из самого сообщения: их выдал
// NextID, и других часов у записи быть не должно.
func (s *Store) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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

	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.tenantLocked(tenant)
	td.msgs[id] = stored{body: body, expiresAt: expiresAt}
	for _, k := range keys {
		td.index[k] = insert(td.index[k], id)
	}
	return nil
}

// tenantLocked отдаёт состояние арендатора, заводя его при первом обращении.
// Вызывается только под mu.
func (s *Store) tenantLocked(tenant string) *tenantData {
	td := s.tenants[tenant]
	if td == nil {
		td = &tenantData{
			msgs:  map[protocol.MessageID]stored{},
			index: map[indexKey][]protocol.MessageID{},
		}
		s.tenants[tenant] = td
	}
	return td
}
