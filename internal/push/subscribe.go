package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

// SubscribeRequest — запрос подписки: разобранный CHANNEL_ID и курсор докачки.
// Подписи каналов проверены при разборе (FR-06), арендатор определён — ядру
// остаются история, реестр и присутствие.
type SubscribeRequest struct {
	Tenant *tenant.Tenant
	Refs   []channel.Ref

	// Cursor — mid из query; nil — курсора нет: клиент подписывается с нуля
	// и историю не запрашивает. Нулевой mid — курсор, как у оригинала, где
	// любой mid по регулярке ^[0-9]{26}$ запрашивает историю после себя
	// (connection.js:53-54): с нулевого — с самого начала (аудит П2-07).
	Cursor *protocol.MessageID
}

// Subscription — результат подписки: накопленное по курсору и живое
// соединение в реестре. Что с ними делать, решает транспорт: long-polling
// отдаёт накопленное и закрывается, WebSocket отправляет его и продолжает
// слушать (docs/compatibility.md §1.5). Соединение регистрируется до чтения
// истории (I2, ADR-0039), поэтому живой поток может принести то, что уже есть
// в докачке, — такие копии транспорт отбрасывает по Seen.
type Subscription struct {
	Backlog []*pb.OutgoingMessage
	Conn    *hub.Conn

	// seen — mid, которые клиент уже получил или получит докачкой: всё, что
	// вернула выборка истории, и сам курсор. Ключ — байты mid как есть.
	seen map[string]struct{}
}

// Seen сообщает, что живое сообщение клиенту уже отдано: оно было в докачке
// или это сообщение его курсора. Сравнение — по точному множеству mid, а не
// «не больше курсора»: в кластере меньший mid с другого инстанса законно
// приходит позже, и такое правило его потеряло бы (ADR-0039).
func (s *Subscription) Seen(m *pb.OutgoingMessage) bool {
	_, ok := s.seen[string(m.GetId())]
	return ok
}

// Subscribe подключает соединение к каналам подписки
// (docs/architecture.md §7.2).
func (c *Core) Subscribe(ctx context.Context, req SubscribeRequest) (*Subscription, error) {
	if req.Tenant == nil {
		return nil, errors.New("арендатор запроса не определён")
	}
	if len(req.Refs) == 0 {
		// Тот же код, что у ошибки разбора: клиенту нет разницы, пустым
		// пришёл список или неразбираемым (4010).
		return nil, fmt.Errorf("%w: подписка без каналов", channel.ErrWrongChannelID)
	}
	limits := c.limitsOf(req.Tenant)
	if len(req.Refs) > limits.MaxChannelsPerRequest {
		// Предел считается по списку, как его прислал клиент, и до всякой
		// работы: ни истории, ни реестра, ни присутствия (ADR-0037).
		return nil, fmt.Errorf("%w: %d в CHANNEL_ID подписки при пределе %d",
			ErrTooManyChannels, len(req.Refs), limits.MaxChannelsPerRequest)
	}
	// Дальше список — без повторов: реестр, докачка и присутствие получают
	// каждый канал по разу (П4-08, ADR-0037).
	refs := uniqueRefs(req.Refs)

	if req.Cursor != nil {
		if err := c.settle(ctx, req.Tenant.ID); err != nil {
			// Клиент ушёл или процесс останавливается — тем же кодом 4011,
			// что у чтения истории, которое стояло бы следом: это не отказ
			// сервера, и транспорт пишет его на debug.
			return nil, fmt.Errorf("%w: подписка с курсором %s не дождалась партии публикаций: %v",
				ErrLastMessages, *req.Cursor, err)
		}
	}
	// Соединение встаёт в реестр раньше, чем читается история (I2,
	// ADR-0039): сообщение, записанное после выборки, иначе разошлось бы,
	// пока соединения в реестре ещё нет, и не досталось бы клиенту никак.
	sub := &Subscription{Conn: c.hub.Add(req.Tenant.ID, refs, limits.MaxConnPerChannel)}
	// Не вернув подписку, соединение снимаем сами — и на отказе, и на панике
	// драйвера, которую поймает net/http: транспорт соединения не получит и
	// снять его не сможет, а в реестре оно занимало бы место канала
	// (max_conn_per_channel) и копило рассылку.
	subscribed := false
	defer func() {
		if !subscribed {
			c.hub.Remove(sub.Conn)
		}
	}()
	if req.Cursor != nil {
		if err := c.catchUp(ctx, req.Tenant.ID, refs, *req.Cursor, sub); err != nil {
			return nil, err
		}
	}
	c.touchOrLog(ctx, req.Tenant.ID, refs)
	subscribed = true
	return sub, nil
}

// settle ждёт, пока конвейер арендатора закончит партию, которую исполняет
// сейчас (ADR-0040). Партия видна в истории целиком раньше, чем разослана, и
// клиент, прочитавший её докачкой, переподключается с курсором её последнего
// mid ещё до рассылки начала партии: подписка, вставшая в реестр в этом окне,
// получила бы живьём mid меньше курсора — повтор и инверсию. Всё, что клиент
// мог прочитать из истории до этого вызова, зафиксировано партией, которая
// исполняется сейчас или уже закончена; следующая партия фиксируется позже и
// несёт mid больше курсора. Подписке без курсора ждать нечего: истории она не
// читала. Ожидание ограничено сроками операций конвейера и контекстом
// подписки.
func (c *Core) settle(ctx context.Context, tenantID string) error {
	c.linesMu.Lock()
	l := c.lines[tenantID]
	c.linesMu.Unlock()
	if l == nil {
		return nil
	}
	l.mu.Lock()
	part, busy := l.part, l.busy
	l.mu.Unlock()
	if !busy || part == nil {
		return nil
	}
	select {
	case <-part:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// uniqueRefs — каналы подписки без повторов, в порядке первого появления.
// Повтор канала у клиента не значит ничего, кроме повтора: подписи
// одинаковых элементов совпадают, и разобранные Ref тоже. Оригинал держит
// соединения канала во множестве (Set), поэтому живая доставка у него и так
// одна, а докачка и отметка присутствия повторов не убирают; у нас они
// убираются сразу для всех потребителей (ADR-0037).
func uniqueRefs(refs []channel.Ref) []channel.Ref {
	if len(refs) < 2 {
		return refs
	}
	seen := make(map[channel.Ref]struct{}, len(refs))
	out := make([]channel.Ref, 0, len(refs))
	for _, r := range refs {
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}

// LastID — последний идентификатор каналов подписки: значение заголовка
// Last-Message-Id, которое long-polling отдаёт по таймауту запроса без курсора
// (FR-13). Пустая история даёт нулевой идентификатор, а не отказ, — заголовок в
// этом случае уходит пустой строкой.
//
// Метод существует ради транспорта: ссылки на Store у него нет и быть не должно
// (NFR-12), а отказ чтения обязан прийти клиенту тем же кодом 4011, что и отказ
// докачки (docs/compatibility.md §5.2).
//
// Прочитанный mid станет курсором клиента, поэтому LastID, как и докачка
// (catchUp), дожидается партии, которую конвейер исполняет к концу чтения:
// партия видна в истории раньше, чем разослана, и без ожидания курсор ушёл бы
// за её сообщения, ещё не дошедшие до соединения (Ф-В7, поправка ADR-0039).
// К возврату всё, что чтение могло увидеть, разослано, и соединение, стоящее в
// реестре, нашло его в своей очереди — отдать его раньше курсора дело
// транспорта.
//
// Не дождавшись партии (срок или уход клиента), LastID отказывает, но
// прочитанный mid возвращает вместе с отказом: на остановке процесса
// транспорт отдаёт его, а не пустой курсор, который начал бы клиента с нуля.
func (c *Core) LastID(ctx context.Context, tn *tenant.Tenant, refs []channel.Ref) (protocol.MessageID, error) {
	if tn == nil {
		return protocol.MessageID{}, errors.New("арендатор запроса не определён")
	}
	start := time.Now()
	id, err := c.store.LastID(ctx, tn.ID, refs)
	c.observeStore(StoreOpLastID, start, err)
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("%w: арендатор %q, каналов %d: %v", ErrLastMessages, tn.ID, len(refs), err)
	}
	if werr := c.settle(ctx, tn.ID); werr != nil {
		return id, fmt.Errorf("%w: арендатор %q, каналов %d: чтение не дождалось партии публикаций, видимой в нём: %v",
			ErrLastMessages, tn.ID, len(refs), werr)
	}
	return id, nil
}

// Unsubscribe снимает соединение с учёта: запрос завершился или клиент ушёл.
func (c *Core) Unsubscribe(conn *hub.Conn) {
	if conn == nil {
		return
	}
	c.hub.Remove(conn)
}

// Touch продлевает метки присутствия соединения по всем его каналам —
// вызывается на каждый входящий pong (FR-39, ADR-0009).
func (c *Core) Touch(ctx context.Context, conn *hub.Conn) error {
	if conn == nil {
		return nil
	}
	return c.touchRefs(ctx, conn.Tenant(), conn.Refs())
}

// touchRefs — единственное место, где ядро зовёт метки присутствия: оба пути,
// подписка и pong, обязаны считать отказ одинаково (NFR-13).
func (c *Core) touchRefs(ctx context.Context, tenantID string, refs []channel.Ref) error {
	err := c.presence.Touch(ctx, tenantID, refs)
	if err != nil {
		c.metrics.DriverFailed(DriverPresence, presenceOpTouch)
	}
	return err
}

// touchOrLog отмечает присутствие, не проваливая подписку: недоступный Presence
// делает channelStats неточным, но доставку не затрагивает
// (docs/architecture.md §9).
func (c *Core) touchOrLog(ctx context.Context, tenantID string, refs []channel.Ref) {
	if err := c.touchRefs(ctx, tenantID, refs); err != nil {
		// Недоступный Presence отказывает на каждую подписку: журнал получает
		// одну запись на окно, метрика отказов драйвера — каждую.
		c.repeats.Log(ctx, c.log, slog.LevelError, "presence-touch/"+tenantID, "метки присутствия не обновлены",
			slog.String("tenant", tenantID), slog.Int("channels", len(refs)), slog.Any("error", err))
	}
}
