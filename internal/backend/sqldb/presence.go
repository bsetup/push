package sqldb

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// defaultOnlineTTL и defaultOnlineDelta — умолчания срока жизни метки
	// (FR-33). Ноль в опциях означает «не задано», как у Store и в
	// memory/presence.go: метка со сроком в ноль секунд протухала бы в тот же
	// миг.
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

// privateMark и publicMark — какая часть канала помечена: приватная или
// публичная. Это два ключа одной метки: клиент спрашивает присутствие тем
// идентификатором, который знает, и оба обязаны отвечать одинаково. Буквы те
// же, что у драйвера redis: одна установка может переехать с одного драйвера
// на другой, и читать в двух хранилищах разные обозначения одного и того же
// незачем.
const (
	privateMark = "p"
	publicMark  = "s"
)

// PresenceOptions — параметры драйвера присутствия. Собираются в DI-корне
// (internal/app).
type PresenceOptions struct {
	// DSN задаёт и адрес, и диалект: имя драйвера в конфигурации у присутствия
	// одно на все СУБД — presence.driver = "sql" (site/content/docs/configuration/params.md).
	DSN string

	OnlineTTL   time.Duration
	OnlineDelta time.Duration

	// OpTimeout и MaxOpenConns — presence.op_timeout и
	// presence.max_open_conns: срок одной операции и предел пула. Ноль —
	// умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// ReadOnly — присутствие только на чтение (inspect, ADR-0041).
	ReadOnly bool

	// Now — часы драйвера. Тест подменяет их, иначе протухание метки
	// проверялось бы ожиданием её срока (online_ttl + online_delta).
	Now func() time.Time

	Logger *slog.Logger
}

// Presence — метки присутствия и реестр процессов в SQL-СУБД.
//
// Жива ли метка, решают часы драйвера по записанному сроку: у SQL нет TTL
// ключа, поэтому правило «online_ttl + online_delta» здесь единственный судья
// (ADR-0025). Протухшие строки убирает sweep на записи, не чаще раза за срок
// жизни метки.
type Presence struct {
	db *DB
	d  *dialect

	// ttl — итоговый срок жизни метки, online_ttl + online_delta.
	ttl time.Duration
	now func() time.Time
	log *slog.Logger

	// sweptAt — время последней уборки протухших меток (sweep); mu охраняет
	// его.
	mu      sync.Mutex
	sweptAt time.Time

	gate gate
	// processPause — шов теста: зовётся в Processes между классификацией
	// мёртвых записей и их удалением, с идентификаторами выборки.
	processPause func(dead []string)
}

// NewPresence открывает подключение и готовит его к работе: схема приводится к
// актуальной при первой удачной связи (gate.go, ADR-0035).
func NewPresence(ctx context.Context, o PresenceOptions) (*Presence, error) {
	db, err := openPool(
		ctx,
		Dialect(o.DSN),
		o.DSN,
		Pool{OpTimeout: o.OpTimeout, MaxOpenConns: o.MaxOpenConns, ReadOnly: o.ReadOnly},
	)
	if err != nil {
		return nil, err
	}

	p := &Presence{
		db:  db,
		d:   db.d,
		ttl: o.OnlineTTL + o.OnlineDelta,
		now: o.Now,
		log: o.Logger,
	}
	if o.OnlineTTL <= 0 {
		p.ttl = defaultOnlineTTL + o.OnlineDelta
	}
	if o.OnlineDelta <= 0 {
		p.ttl += defaultOnlineDelta
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	p.gate.prepare = prepareDB(db, componentPresence, db.d.presenceSteps, p.log)
	if err := p.gate.start(ctx, "присутствие", p.log); err != nil {
		_ = db.Close()
		return nil, err
	}
	return p, nil
}

// begin открывает одну операцию порта: срок presence.op_timeout и готовность
// драйвера (gate).
func (p *Presence) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := p.db.op(ctx)
	if err := p.gate.pass(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}

func (p *Presence) Close() error { return p.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта.
func (p *Presence) Ping(ctx context.Context) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return p.db.PingContext(ctx)
}
