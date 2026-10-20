package hub

import (
	"context"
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
	// у этого отказа нет: у оригинала механизма backpressure не было вовсе, и
	// воспроизводить нечего — клиент переподключится и докачает по mid.
	ReasonOverflow
	// ReasonEvicted — вытеснено лимитом max_conn_per_channel (FR-35): самая
	// старая связь канала уступает место новой.
	ReasonEvicted
	// ReasonResync — подписка на шину восстановилась после разрыва (П4-07,
	// ADR-0044): конверты за разрыв соединению не пришли, и докачать их
	// клиент может только переподключившись со своим курсором.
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
		return "шина восстановлена после разрыва"
	default:
		return "неизвестно"
	}
}

// Code — прикладной код, который клиент увидит в кадре закрытия. Есть он
// только у вытеснения: 4029 «Too many connections» пришёл от оригинала
// (docs/compatibility.md §9.1). Нулевое значение означает «прикладного кода
// нет» — транспорт закрывает соединение штатным кодом транспорта.
func (r Reason) Code() protocol.Code {
	if r == ReasonEvicted {
		return protocol.CodeTooManyConnections
	}
	return 0
}

// Conn — соединение в реестре. Реестр не пишет в сокет сам: он кладёт
// сообщение в буферизованный канал соединения, а вычитывает его единственная
// горутина-писатель на стороне транспорта. Так порядок доставки одному
// подписчику сохраняется (NFR-25), рассылка не ждёт медленного клиента под
// блокировкой (NFR-24), а память ограничена пределом буфера писателя в байтах,
// умноженным на число соединений (NFR-26, ADR-0005, ADR-0043).
type Conn struct {
	tenant string
	refs   []channel.Ref
	out    chan *protocol.Outgoing

	// ctx отменяется, когда соединение выбыло из реестра: Done — его канал, а
	// сам контекст нужен писателю, чтобы оборвать запись, начатую до
	// переполнения (ADR-0043).
	ctx    context.Context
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

// Out — очередь исходящих сообщений соединения. Каждое взятое из неё
// сообщение потребитель обязан отпустить вызовом Release, когда отдал его
// клиенту или отказался от него: до этого его цена занимает буфер писателя.
func (c *Conn) Out() <-chan *protocol.Outgoing { return c.out }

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
// клиента и без повторов — ядро убирает их раньше (ADR-0037).
func (c *Conn) Refs() []channel.Ref { return c.refs }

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
// соединения) не должно ни переписывать причину, ни отменять контекст
// второй раз — первая причина и есть настоящая.
func (c *Conn) close(r Reason) bool {
	closed := false
	c.once.Do(func() {
		c.reason.Store(int32(r))
		c.cancel()
		closed = true
	})
	return closed
}
