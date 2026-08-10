package sqldb

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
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
}

// NewPresence открывает подключение и приводит схему к актуальной.
func NewPresence(ctx context.Context, o PresenceOptions) (*Presence, error) {
	db, err := Open(ctx, Dialect(o.DSN), o.DSN)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db, db.d.presenceSchema); err != nil {
		_ = db.Close()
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
	return p, nil
}

func (p *Presence) Close() error { return p.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта.
func (p *Presence) Ping(ctx context.Context) error { return p.db.PingContext(ctx) }

// Touch помечает обе части каждого канала подписки (ADR-0009, FR-39). Все
// метки одного вызова уходят одним запросом: у соединения каналов бывает
// несколько, и запрос на каждую метку отдельно стоил бы стольких же обращений
// к СУБД.
func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	marks := markKeys(rcpt)
	if len(marks) == 0 {
		return nil
	}

	until := p.now().Add(p.ttl).UnixNano()
	args := make([]any, 0, 4*len(marks)+1)
	rows := make([]string, 0, len(marks))
	for _, m := range marks {
		rows = append(rows, "(?, ?, ?, ?)")
		args = append(args, tenant, m.kind, m.channel, until)
	}
	if p.d.repeatsExpiry {
		// MySQL не умеет сослаться на вставляемую строку иначе как устаревшим
		// VALUES(col), но срок у всех меток одного вызова общий — значит
		// хватает обычного плейсхолдера, наполненного тем же значением.
		args = append(args, until)
	}

	// В конкатенацию идут только плейсхолдеры по числу меток; значения уходят
	// аргументами запроса и в текст не попадают.
	stmt := `INSERT INTO presence_marks (tenant, kind, channel, expires_at) VALUES ` + //nolint:gosec // G202: склеиваются только placeholders
		strings.Join(rows, ", ") + p.d.renewExpiry
	if _, err := p.db.ExecContext(ctx, p.d.bind(stmt), args...); err != nil {
		return fmt.Errorf("отметка присутствия арендатора %q: %w", tenant, err)
	}

	p.sweep(ctx)
	return nil
}

// Online отвечает по каждому каналу в порядке запроса. Канал с обеими частями
// считается онлайн, если жива хоть одна из них: части — не разные каналы, а
// два имени одного.
func (p *Presence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	out := make([]bool, len(rcpt))
	marks := markKeys(rcpt)
	if len(marks) == 0 {
		return out, nil
	}

	args := make([]any, 0, 2*len(marks)+2)
	args = append(args, tenant, p.now().UnixNano())
	pairs := make([]string, 0, len(marks))
	for _, m := range marks {
		pairs = append(pairs, "(?, ?)")
		args = append(args, m.kind, m.channel)
	}

	query := `SELECT kind, channel FROM presence_marks
		WHERE tenant = ? AND expires_at > ? AND (kind, channel) IN (` + //nolint:gosec // G202: склеиваются только placeholders
		strings.Join(pairs, ", ") + `)`
	rows, err := p.db.QueryContext(ctx, p.d.bind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("чтение присутствия арендатора %q: %w", tenant, err)
	}
	defer func() { _ = rows.Close() }()

	alive := make(map[mark]bool, len(marks))
	for rows.Next() {
		var m mark
		if err := rows.Scan(&m.kind, &m.channel); err != nil {
			return nil, fmt.Errorf("чтение присутствия арендатора %q: %w", tenant, err)
		}
		alive[m] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение присутствия арендатора %q: %w", tenant, err)
	}

	// Ответ обязан идти позиция в позицию с запросом, а меток у канала одна
	// или две — поэтому раскладка считается заново, а не по порядку строк
	// ответа: у СУБД он свой.
	for i, ref := range rcpt {
		for _, m := range refMarks(ref) {
			if alive[m] {
				out[i] = true
				break
			}
		}
	}
	return out, nil
}

// PublishStats публикует запись этого процесса, проставляя ей время по часам
// драйвера: по нему же запись потом признают мёртвой, и брать его из двух
// разных источников нельзя. Время лежит и отдельной колонкой — по ней идёт
// вычистка мёртвых, а разбирать ради неё JSON каждой записи незачем.
func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
	s.At = p.now()
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("кодирование записи процесса %q: %w", s.UID, err)
	}

	args := []any{s.UID, s.At.UnixNano(), string(raw)}
	if p.d.repeatsProcess {
		args = append(args, s.At.UnixNano(), string(raw))
	}
	stmt := `INSERT INTO presence_processes (uid, at, stats) VALUES (?, ?, ?)` + p.d.replaceProcess
	if _, err := p.db.ExecContext(ctx, p.d.bind(stmt), args...); err != nil {
		return fmt.Errorf("публикация записи процесса %q: %w", s.UID, err)
	}
	return nil
}

// Processes отдаёт живые записи, вычищая мёртвые прямо на чтении (FR-40).
func (p *Presence) Processes(ctx context.Context) ([]push.ProcessStats, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT uid, at, stats FROM presence_processes`)
	if err != nil {
		return nil, fmt.Errorf("чтение записей процессов: %w", err)
	}
	defer func() { _ = rows.Close() }()

	deadline := p.now().Add(-p.ttl).UnixNano()
	var (
		out  []push.ProcessStats
		dead []string
	)
	for rows.Next() {
		var (
			uid  string
			at   int64
			raw  string
			stat push.ProcessStats
		)
		if err := rows.Scan(&uid, &at, &raw); err != nil {
			return nil, fmt.Errorf("чтение записей процессов: %w", err)
		}
		// Битая запись — тот же мёртвый процесс: читать её всё равно нечем.
		if at <= deadline || json.Unmarshal([]byte(raw), &stat) != nil {
			dead = append(dead, uid)
			continue
		}
		out = append(out, stat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение записей процессов: %w", err)
	}
	p.forget(ctx, dead)

	// Порядок — по uid: у выдачи /server-stat/ порядок контрактом не задан, а
	// устойчивый ответ читать и сравнивать проще, чем случайный.
	slices.SortFunc(out, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return out, nil
}

// forget убирает мёртвые записи процессов. Отказ уборки не отменяет ответ:
// выдача уже собрана, а неубранная запись мёртвой и останется.
func (p *Presence) forget(ctx context.Context, dead []string) {
	if len(dead) == 0 {
		return
	}

	args := make([]any, len(dead))
	for i, uid := range dead {
		args[i] = uid
	}
	stmt := `DELETE FROM presence_processes WHERE uid IN (?` + //nolint:gosec // G202: склеиваются только placeholders
		strings.Repeat(", ?", len(dead)-1) + `)`
	if _, err := p.db.ExecContext(ctx, p.d.bind(stmt), args...); err != nil {
		p.log.Error("мёртвые записи процессов не вычищены",
			slog.Int("processes", len(dead)), slog.Any("error", err))
		return
	}
	p.log.Info("записи мёртвых процессов вычищены", slog.Any("uids", dead))
}

// sweep убирает протухшие метки — не чаще раза за срок жизни метки. TTL у
// строки нет, а метка обновляется по pong каждые online_ttl: без уборки
// таблица росла бы числом каналов, когда-либо бывших онлайн. Отдельной
// горутины у уборки нет сознательно — у неё был бы собственный лайфсайкл ради
// одного DELETE, а поводов убирать ровно столько же, сколько отметок.
func (p *Presence) sweep(ctx context.Context) {
	now := p.now()

	p.mu.Lock()
	if now.Sub(p.sweptAt) < p.ttl {
		p.mu.Unlock()
		return
	}
	p.sweptAt = now
	p.mu.Unlock()

	if _, err := p.db.ExecContext(ctx,
		p.d.bind(`DELETE FROM presence_marks WHERE expires_at <= ?`), now.UnixNano()); err != nil {
		p.log.Error("протухшие метки присутствия не вычищены", slog.Any("error", err))
	}
}

// mark — одна метка: часть канала и его идентификатор.
type mark struct {
	kind    string
	channel string
}

// refMarks — метки одного канала: приватная, публичная или обе.
func refMarks(ref channel.Ref) []mark {
	marks := make([]mark, 0, 2)
	if !ref.Private.IsZero() {
		marks = append(marks, mark{kind: privateMark, channel: ref.Private.Hex()})
	}
	if ref.HasPublic {
		marks = append(marks, mark{kind: publicMark, channel: ref.Public.Hex()})
	}
	return marks
}

// markKeys — метки всех каналов подписки.
func markKeys(rcpt []channel.Ref) []mark {
	marks := make([]mark, 0, 2*len(rcpt))
	for _, ref := range rcpt {
		marks = append(marks, refMarks(ref)...)
	}
	return marks
}
