package sqldb

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// Умолчания срока жизни метки (FR-33). Нулевое значение в опциях означает
	// «не задано»: метка со сроком в ноль секунд протухала бы в тот же миг, и
	// такая опечатка в конфиге стоила бы всего присутствия.
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

// Какая часть канала помечена: приватная или публичная. Это два ключа одной
// метки — клиент спрашивает присутствие тем идентификатором, который знает, и
// оба обязаны отвечать одинаково. Буквы те же, что у драйвера redis: одна
// установка может переехать с одного драйвера на другой, и читать в двух
// хранилищах разные обозначения одного и того же незачем.
const (
	privateMark = "p"
	publicMark  = "s"
)

// PresenceOptions — параметры драйвера присутствия. Собираются в DI-корне
// (internal/app).
type PresenceOptions struct {
	// DSN задаёт и адрес, и диалект: имя драйвера в конфигурации у присутствия
	// одно на все СУБД — presence.driver = "sql" (docs/configuration.md §5).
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

	// Now — часы драйвера. Вынесены полем потому, что протухание метки иначе
	// проверялось бы двухминутным ожиданием.
	Now func() time.Time

	Logger *slog.Logger
}

// Presence — метки присутствия и реестр процессов в SQL-СУБД.
//
// Жива ли метка, решают часы драйвера по записанному сроку: у SQL нет TTL
// ключа вовсе, поэтому правило «online_ttl + online_delta» здесь единственный
// судья, а протухшие строки убирает проход по расписанию — не чаще раза за
// срок жизни метки и на плечах уже идущей записи.
type Presence struct {
	db *DB
	d  *dialect

	// ttl — итоговый срок жизни метки, online_ttl + online_delta.
	ttl time.Duration
	now func() time.Time
	log *slog.Logger

	// sweptAt — время последней уборки протухших меток. Отдельная горутина
	// ради неё не заводится: уборка дешевле собственного лайфсайкла, а поводов
	// для неё ровно столько же, сколько записей.
	mu      sync.Mutex
	sweptAt time.Time

	gate gate
}

// NewPresence открывает подключение и приводит схему к актуальной.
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
