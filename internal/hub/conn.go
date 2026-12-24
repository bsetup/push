package hub

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Reason — почему соединение выбыло из реестра. Тип нужен потому, что решение
// принимает реестр, а закрывает сокет транспорт: он обязан узнать причину, не
// пересобирая её из состояния.
type Reason int32

const (
	// ReasonActive — соединение в реестре; закрывать нечего.
	ReasonActive Reason = iota
	// ReasonRemoved — снято штатно: клиент ушёл или транспорт завершил запрос.
	ReasonRemoved
	// ReasonOverflow — буфер писателя переполнен (ADR-0005). Прикладного кода
	// у этого отказа нет: у оригинала backpressure не было, и воспроизводить
	// нечего. Клиент переподключится и докачает по mid.
	ReasonOverflow
	// ReasonEvicted — вытеснено лимитом max_conn_per_channel (FR-35): самая
	// старая связь канала уступает место новой.
	ReasonEvicted
	// ReasonResync — подписка на шину восстановилась после разрыва
	// (ADR-0044) или издатель потерял конверты арендатора соединения (разрыв
	// номеров, ADR-0080): конверты соединению не пришли, и докачать их клиент
	// может только переподключившись со своим курсором. Накопленное в очереди
	// такому соединению не отдаётся: курсор клиента перешагнул бы
	// потерянные конверты.
	ReasonResync
)

func (r Reason) String() string {
	switch r {
	case ReasonActive:
		return "активно"
	case ReasonRemoved:
		return "снято с учёта"
	case ReasonOverflow:
		return "буфер писателя переполнен"
	case ReasonEvicted:
		return "вытеснено лимитом соединений на канал"
	case ReasonResync:
		return "конверты шины потеряны: снято ради докачки"
	default:
		return "неизвестно"
	}
}

// Code — прикладной код, который клиент увидит в кадре закрытия. Есть он
// только у вытеснения: 4029 «Too many connections» пришёл от оригинала
// (site/content/docs/compatibility/errors.md §9.1). Нулевое значение означает «прикладного кода
// нет» — транспорт закрывает соединение штатным кодом транспорта.
func (r Reason) Code() protocol.Code {
	if r == ReasonEvicted {
		return protocol.CodeTooManyConnections
	}
	return 0
}

// Conn — соединение в реестре. Реестр не пишет в сокет сам: он кладёт
// сообщение в очередь соединения, а вычитывает её единственная
// горутина-писатель на стороне транспорта. Так порядок доставки одному
// подписчику сохраняется (NFR-25), рассылка не ждёт медленного клиента под
// блокировкой (NFR-24), а память ограничена пределом буфера писателя в байтах,
// умноженным на число соединений (NFR-26, ADR-0005, ADR-0043).
//
// Очередь ограничена только байтами, второго предела по числу мест у неё
// нет (поправка ADR-0043): конвейер рассылает партию подряд, до
// push.partMessages сообщений, и всплеск одному соединению равен составу
// партии, а не числу сообщений за одну запись в сокет. Число всё равно
// ограничено: каждое сообщение стоит не меньше постоянной надбавки
// (protocol.Outgoing.Size). Срез, а не канал фиксированной ёмкости: канал под
// целую партию занимал бы у каждого соединения память под все её места
// заранее, а массив среза — по длине очереди: растёт под всплеск и
// сжимается, когда она укоротилась (compact).
type Conn struct {
	tenant string
	refs   []channel.Ref

	// mu охраняет очередь; ready — сигнал «в очереди что-то есть» с одним
	// местом: рассылка не ждёт потребителя, потребитель — рассылку.
	mu    sync.Mutex
	queue []*protocol.Outgoing
	head  int
	ready chan struct{}

	// ctx отменяется, когда соединение выбыло из реестра: Done — его канал, а
	// сам контекст нужен писателю, чтобы оборвать запись, начатую до
	// переполнения (ADR-0043). Контекст — жизнь записи писателя, а не запроса,
	// поэтому он поле, а не параметр.
	ctx    context.Context //nolint:containedctx // жизнь записи писателя, а не запроса (ADR-0043)
	cancel context.CancelFunc

	// buffered — цена сообщений, отданных соединению и ещё не отданных
	// клиенту: в очереди, в окне коалесцирования писателя и в записи.
	// Растёт в рассылке, убывает по Release потребителя.
	buffered atomic.Int64

	// binds — участие в приватных каналах, по одному на канал (alias.go).
	// Собирается в Add до регистрации и дальше не меняется.
	binds []binding

	once   sync.Once
	reason atomic.Int32
}

// Ready — сигнал, что в очереди исходящих есть сообщение: потребитель ждёт
// его в select наравне с Done и своими сроками, а взятое забирает Take.
// Сигнал бывает и ложным — очередь уже вычитана, — тогда Take отдаёт nil.
func (c *Conn) Ready() <-chan struct{} { return c.ready }

// Take забирает из очереди исходящих очередное сообщение, не дожидаясь, или
// nil, если очередь пуста. Осталось ещё — сигнал Ready взводится снова. Каждое
// взятое сообщение потребитель обязан отпустить вызовом Release, когда отдал
// его клиенту или отказался от него: до этого его цена занимает буфер писателя.
func (c *Conn) Take() *protocol.Outgoing {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.head == len(c.queue) {
		return nil
	}
	o := c.queue[c.head]
	c.queue[c.head] = nil
	c.head++
	switch {
	case c.head == len(c.queue):
		// Опустевшая очередь переиспользует массив: выросший под всплеск
		// compact сжал ещё по ходу вычитывания, к последнему сообщению он не
		// больше retainedQueue, а поток по сообщению не выделяет его заново.
		c.queue = c.queue[:0]
		c.head = 0
		return o
	case c.head >= len(c.queue)-c.head:
		c.compact()
	}
	c.signal()
	return o
}

// compact сдвигает непрочитанное в начало массива, когда прочитанный префикс
// дорос до половины очереди. Без этого append дописывал бы к массиву вместе с
// префиксом, и потребитель, всё время отстающий хоть на одно сообщение
// (писатель WebSocket под плотным потоком), растил бы массив на каждое
// сообщение потока, мимо предела в байтах. Сдвиг, а не кольцевой
// буфер: рост остаётся за append, а копия — не больше одной на элемент за
// каждое удвоение префикса, то есть O(1) на сообщение. Массив, выросший под
// всплеск, сжимается, когда очередь стала вчетверо короче него.
// Вызывается только под c.mu.
func (c *Conn) compact() {
	rest := c.queue[c.head:]
	if cap(c.queue) > retainedQueue && 4*len(rest) < cap(c.queue) {
		c.queue = append(make([]*protocol.Outgoing, 0, max(2*len(rest), retainedQueue)), rest...)
		c.head = 0
		return
	}
	n := copy(c.queue, rest)
	clear(c.queue[n:])
	c.queue = c.queue[:n]
	c.head = 0
}

// Queued — сколько сообщений ждёт в очереди исходящих.
func (c *Conn) Queued() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue) - c.head
}

// retainedQueue — ёмкость массива очереди, ниже которой compact его не
// сжимает: малый массив соединение держит всегда, выросший под всплеск —
// только пока очередь длинная.
const retainedQueue = 64

// push кладёт сообщение в конец очереди и взводит сигнал. Цена сообщения к
// этому времени уже занята в буфере (reserve).
func (c *Conn) push(o *protocol.Outgoing) {
	c.mu.Lock()
	c.queue = append(c.queue, o)
	c.mu.Unlock()
	c.signal()
}

// signal взводит Ready, не дожидаясь потребителя: место у сигнала одно, и
// взведённый второй раз он ничего не теряет.
func (c *Conn) signal() {
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

// Release освобождает в буфере писателя цену отданного сообщения.
func (c *Conn) Release(o *protocol.Outgoing) { c.buffered.Add(-o.Size()) }

// Done закрывается, когда соединение выбыло из реестра: транспорту остаётся
// закрыть сокет причиной из Reason.
func (c *Conn) Done() <-chan struct{} { return c.ctx.Done() }

// Context отменяется вместе с Done; причина выбытия к этому моменту уже в
// Reason.
func (c *Conn) Context() context.Context { return c.ctx }

// Reason — причина выбытия; до выбытия — ReasonActive.
func (c *Conn) Reason() Reason { return Reason(c.reason.Load()) }

// Tenant — арендатор соединения: лимиты и статистика считаются поарендно
// (FR-44).
func (c *Conn) Tenant() string { return c.tenant }

// Refs — каналы подписки в том виде, в каком их получил Add: в порядке
// клиента и без повторов, их убирает ядро до Add (ADR-0037). Копией: срез
// уходит в порты (Presence.Touch на pong, Store.LastID на таймауте
// long-polling), и что драйвер с ним сделает, реестру неподвластно.
func (c *Conn) Refs() []channel.Ref { return slices.Clone(c.refs) }

// reserve занимает в буфере цену сообщения, если она помещается в предел.
// Пустой буфер принимает и сообщение крупнее предела: иначе такое сообщение не
// дошло бы ни до кого, сколько бы клиент ни читал.
func (c *Conn) reserve(size, limit int64) bool {
	for {
		held := c.buffered.Load()
		if held > 0 && held+size > limit {
			return false
		}
		if c.buffered.CompareAndSwap(held, held+size) {
			return true
		}
	}
}

// closed сообщает, выбыло ли соединение.
func (c *Conn) closed() bool { return c.ctx.Err() != nil }

// close срабатывает единожды: повторное выбытие (снятие уже вытесненного
// соединения) не переписывает причину и не отменяет контекст второй раз.
// Причину хранит первое выбытие.
func (c *Conn) close(r Reason) bool {
	closed := false
	c.once.Do(func() {
		c.reason.Store(int32(r))
		c.cancel()
		closed = true
	})
	return closed
}
