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

// Порядок mid, истории, локальной рассылки и шины совпадает (ADR-0039, ADR-0040).

const (
	defaultQueueMessages = 10_000
	defaultQueueBytes    = 64 << 20

	// Группа не делится: превышающая предел идёт отдельной партией (ADR-0040).
	partMessages = 1000
	partRefs     = 10_000
	partBytes    = 8 << 20
)

var ErrQueueFull = errors.New("очередь публикаций арендатора переполнена")

// mid выдаётся при исполнении, чтобы его порядок совпадал с очередью.
type draft struct {
	msg  *pb.OutgoingMessage
	rcpt []channel.Ref

	restart bool
}

type group struct {
	drafts []draft
	bytes  int
	refs   int
	done   chan struct{}

	// err и sent пишутся до закрытия done и читаются после него.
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

func (g *group) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

// Отмена ожидания не отменяет исполнение группы (ADR-0039).
func (g *group) wait(ctx context.Context) error {
	select {
	case <-g.done:
		return g.err
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errWaitInterrupted, ctx.Err())
	}
}

var errWaitInterrupted = errors.New("ожидание публикации прервано, она исполняется без ожидающего")

type line struct {
	tenant string

	mu    sync.Mutex
	queue []*group
	msgs  int
	bytes int
	busy  bool
	idle  chan struct{}

	// part закрывается после фиксации и рассылки всей партии.
	part chan struct{}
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

// Пустая очередь принимает большую группу, иначе она не сможет опубликоваться.
func (c *Core) enqueue(tenantID string, g *group, trust Trust, limited bool) error {
	l := c.lineOf(tenantID)
	messages, bytes := c.queueRoom(trust)
	l.mu.Lock()
	defer l.mu.Unlock()
	if limited && l.msgs > 0 &&
		(l.msgs+len(g.drafts) > messages || l.bytes+g.bytes > bytes) {
		return fmt.Errorf("%w: арендатор %q, источник %s, в очереди сообщений %d и байт %d при доступных ему %d и %d",
			ErrQueueFull, tenantID, trust, l.msgs, l.bytes, messages, bytes)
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

// Недоверенный порог применяется ко всей очереди, а не только недоверенным группам (ADR-0054).
func (c *Core) queueRoom(trust Trust) (messages, bytes int) {
	if trust == Trusted {
		return c.queueMessages, c.queueBytes
	}
	return c.queueMessages / 2, c.queueBytes / 2
}

func (c *Core) drive(l *line) {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			// Пустой подсрез удерживал бы массив всплеска у затихшего арендатора.
			l.queue = nil
			l.busy = false
			close(l.idle)
			l.mu.Unlock()
			return
		}
		part := l.take()
		settled := make(chan struct{})
		l.part = settled
		l.mu.Unlock()

		c.runGuarded(l.tenant, part)
		close(settled)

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

// take вызывается под l.mu.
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

func opContext(d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), d)
}

func stack() string { return string(debug.Stack()) }
