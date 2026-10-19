package hub

import (
	"sync"
	"sync/atomic"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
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
// блокировкой (NFR-24), а память ограничена размером буфера, умноженным на
// число соединений (NFR-26, ADR-0005).
type Conn struct {
	tenant string
	refs   []channel.Ref
	out    chan *pb.OutgoingMessage
	done   chan struct{}

	// binds — участие в приватных каналах, по одному на канал (alias.go).
	// Собирается в Add до регистрации и дальше не меняется.
	binds []binding

	once   sync.Once
	reason atomic.Int32
}

// Out — очередь исходящих сообщений соединения.
func (c *Conn) Out() <-chan *pb.OutgoingMessage { return c.out }

// Done закрывается, когда соединение выбыло из реестра: транспорту остаётся
// закрыть сокет причиной из Reason.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Reason — причина выбытия; до выбытия — ReasonActive.
func (c *Conn) Reason() Reason { return Reason(c.reason.Load()) }

// Tenant — арендатор соединения: лимиты и статистика считаются поарендно
// (FR-44).
func (c *Conn) Tenant() string { return c.tenant }

// Refs — каналы подписки в том виде, в каком их получил Add: в порядке
// клиента и без повторов — ядро убирает их раньше (ADR-0037).
func (c *Conn) Refs() []channel.Ref { return c.refs }

// close срабатывает единожды: повторное выбытие (снятие уже вытесненного
// соединения) не должно ни паниковать на закрытии канала, ни переписывать
// причину — первая и есть настоящая.
func (c *Conn) close(r Reason) bool {
	closed := false
	c.once.Do(func() {
		c.reason.Store(int32(r))
		close(c.done)
		closed = true
	})
	return closed
}
