package push

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

// Конвейер публикаций арендатора (ADR-0039, ADR-0040). Публикации одного
// арендатора исполняет одна горутина, партиями по очереди: выдача mid и запись
// партии одной операцией хранилища (Store.Commit), затем рассылка её сообщений
// локальным соединениям и конверты на шину — в порядке mid. Порядок mid
// совпадает с порядком, в котором сообщения становятся видны в истории,
// расходятся подписчикам и уходят на шину (инвариант I1): клиент с курсором не
// теряет сообщение, разосланное раньше, чем оно легло в историю (П4-01), и не
// получает меньший mid после большего (П4-02).
//
// Горутина живёт, пока у арендатора есть работа: первая группа в пустую
// очередь её запускает, опустевшая очередь — останавливает.

const (
	// defaultQueueMessages и defaultQueueBytes — предел очереди арендатора:
	// сообщений и байт тел, считая исполняемую группу. Подтверждение приёма
	// уходит издателю раньше исполнения (ADR-0004), поэтому придержать
	// издателя нечем, и предел — единственное, что ограничивает память при
	// хранилище медленнее потока публикаций. Ключей конфигурации у предела
	// нет — по той же причине, что у буфера писателя (ADR-0005): значение — это
	// компромисс памяти и терпимости к всплеску, а не настройка эксплуатанта.
	defaultQueueMessages = 10_000
	defaultQueueBytes    = 64 << 20

	// partMessages, partRefs и partBytes — предел партии: сколько подряд
	// идущих групп конвейер отдаёт хранилищу одной операцией (ADR-0040).
	// Группа не делится никогда, и группа крупнее предела идёт партией одна.
	// Предел держит размер транзакции и задержку её сообщений; ключей
	// конфигурации у него нет по той же причине, что у очереди.
	partMessages = 1000
	partRefs     = 10_000
	partBytes    = 8 << 20
)

// ErrQueueFull — очередь публикаций арендатора полна: публикация отвергнута до
// выдачи mid. Прикладного кода у отказа нет — таблица кодов принадлежит
// контракту и новых значений не приобретает, — поэтому издатель с ответом
// получает 500, остальные — запись в журнале и метрику.
var ErrQueueFull = errors.New("очередь публикаций арендатора переполнена")

// draft — сообщение в очереди: всё, кроме mid и времени создания, — их выдаёт
// хранилище в момент исполнения, иначе порядок mid разошёлся бы с порядком
// очереди.
type draft struct {
	msg  *pb.OutgoingMessage
	rcpt []channel.Ref
	kind string

	// restart — SERVER_RESTART: адресован каждому соединению арендатора, а не
	// каналам, на шину не уходит и публикацией не считается (ADR-0007).
	restart bool
}

// group — батч одного издателя. В очередь он встаёт целиком, и mid его
// сообщения получают подряд, в порядке батча: чужая публикация между ними не
// вклинится.
type group struct {
	drafts []draft
	bytes  int
	refs   int
	done   chan struct{}

	// err и sent пишет конвейер до закрытия done, читают — после.
	err  error
	sent int
}

func newGroup(drafts []draft) *group {
	g := &group{drafts: drafts, done: make(chan struct{})}
	for _, d := range drafts {
		g.bytes += len(d.msg.GetBody())
		g.refs += len(d.rcpt)
	}
	return g
}

// fail запоминает первый отказ группы: его и получит ожидающий.
func (g *group) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

// wait ждёт исполнения группы. Отмена ожидающего исполнения не отменяет:
// группа уже в очереди, и клиент, ушедший сразу за кадром, иначе отменял бы
// собственное сообщение — а ответить ему всё равно нечем.
func (g *group) wait(ctx context.Context) error {
	select {
	case <-g.done:
		return g.err
	case <-ctx.Done():
		return fmt.Errorf("ожидание публикации прервано, она исполняется без ожидающего: %w", ctx.Err())
	}
}

// line — конвейер одного арендатора: очередь групп и признак живой горутины.
type line struct {
	tenant string

	mu    sync.Mutex
	queue []*group
	msgs  int
	bytes int
	busy  bool
	idle  chan struct{}
}

func (c *Core) lineOf(tenantID string) *line {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	l := c.lines[tenantID]
	if l == nil {
		l = &line{tenant: tenantID}
		c.lines[tenantID] = l
	}
	return l
}

// enqueue ставит группу в конвейер арендатора. Предел очереди не мешает
// группе, пришедшей в пустую очередь, — иначе батч крупнее предела не
// публиковался бы никогда; limited = false снимает предел совсем — так встаёт
// SERVER_RESTART, которому отказывать нельзя.
func (c *Core) enqueue(tenantID string, g *group, limited bool) error {
	l := c.lineOf(tenantID)
	l.mu.Lock()
	defer l.mu.Unlock()
	if limited && l.msgs > 0 &&
		(l.msgs+len(g.drafts) > c.queueMessages || l.bytes+g.bytes > c.queueBytes) {
		return fmt.Errorf("%w: арендатор %q, в очереди сообщений %d и байт %d",
			ErrQueueFull, tenantID, l.msgs, l.bytes)
	}
	l.queue = append(l.queue, g)
	l.msgs += len(g.drafts)
	l.bytes += g.bytes
	c.metrics.PublishQueue(tenantID, l.msgs)
	if !l.busy {
		l.busy = true
		l.idle = make(chan struct{})
		go c.drive(l)
	}
	return nil
}

// drive — горутина конвейера: исполняет партии по одной, пока очередь не
// опустеет.
func (c *Core) drive(l *line) {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			l.busy = false
			close(l.idle)
			l.mu.Unlock()
			return
		}
		part := l.take()
		l.mu.Unlock()

		c.runGuarded(l.tenant, part)

		l.mu.Lock()
		for _, g := range part {
			l.msgs -= len(g.drafts)
			l.bytes -= g.bytes
		}
		c.metrics.PublishQueue(l.tenant, l.msgs)
		l.mu.Unlock()
		for _, g := range part {
			close(g.done)
		}
	}
}

// take снимает с головы очереди партию — подряд идущие группы в пределах
// partMessages, partRefs и partBytes, не меньше одной. Пока исполняется
// партия, издатели ставят новые группы, и следующая партия забирает их все
// разом: круг до хранилища — на партию, а не на сообщение (ADR-0040).
// Вызывается только под l.mu.
func (l *line) take() []*group {
	n, msgs, refs, bytes := 0, 0, 0, 0
	for ; n < len(l.queue); n++ {
		g := l.queue[n]
		if n > 0 && (msgs+len(g.drafts) > partMessages || refs+g.refs > partRefs || bytes+g.bytes > partBytes) {
			break
		}
		msgs, refs, bytes = msgs+len(g.drafts), refs+g.refs, bytes+g.bytes
	}
	part := make([]*group, n)
	copy(part, l.queue[:n])
	clear(l.queue[:n])
	l.queue = l.queue[n:]
	return part
}

// Drain дожидается, пока опустеют конвейеры и очереди шины всех арендаторов.
// Остановке это нужно ради групп, чей ожидающий ушёл раньше исполнения, и ради
// конвертов, ещё не ушедших на шину: закрыть драйверы под ними значило бы
// потерять уже принятые публикации. Срок вышел — отказ называет, чья очередь
// не опустела: у конвейера это сообщения (висит хранилище), у очереди шины —
// конверты остальным инстансам (висит шина), и разбирать их надо по-разному.
func (c *Core) Drain(ctx context.Context) error {
	for {
		what, idle := c.busyLine()
		if idle == nil {
			what, idle = c.busyCourier()
		}
		if idle == nil {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return fmt.Errorf("%s не опустела к сроку: %w", what, ctx.Err())
		}
	}
}

// busyLine — какой-нибудь занятый конвейер: его имя для отказа и сигнал
// простоя, или nil.
func (c *Core) busyLine() (string, <-chan struct{}) {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	for tenantID, l := range c.lines {
		l.mu.Lock()
		busy, idle, queued := l.busy, l.idle, l.msgs
		l.mu.Unlock()
		if busy {
			return fmt.Sprintf("очередь конвейера публикаций арендатора %q (сообщений: %d; висит хранилище)", tenantID, queued), idle
		}
	}
	return "", nil
}

// opContext — контекст одной операции конвейера. Он не наследует контекст
// издателя: отмена ожидающего не отменяет исполнение (ADR-0039), а срок —
// свой у каждой операции. Нулевой срок означает «драйвер ограничит сам».
func opContext(d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), d)
}

// stack — стек текущей горутины для записи о панике.
func stack() string { return string(debug.Stack()) }
