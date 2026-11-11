package memory

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

const (
	// Умолчания срока жизни метки (FR-33). Как и у Store, нулевое значение в
	// опциях означает «не задано»: метка со сроком в ноль секунд протухала бы
	// в тот же миг, и такая опечатка в конфиге стоила бы всего присутствия.
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

// PresenceOptions — параметры драйвера присутствия. Часы вынесены полем по той
// же причине, что и у Store: протухание метки иначе проверялось бы
// двухминутным ожиданием.
type PresenceOptions struct {
	OnlineTTL   time.Duration
	OnlineDelta time.Duration
	Now         func() time.Time
	Logger      *slog.Logger
}

// Presence — метки присутствия и реестр процессов в памяти процесса. Драйвер
// обслуживает пресет standalone, где процесс один: «весь кластер» и «этот
// процесс» там одно и то же, и общего хранилища не требуется.
type Presence struct {
	now func() time.Time
	// ttl — итоговый срок жизни метки, online_ttl + online_delta: составные
	// части по отдельности драйверу не нужны, а сумма нужна на каждой отметке.
	ttl time.Duration
	log *slog.Logger

	mu    sync.Mutex
	marks map[markKey]time.Time
	// sweepAt — когда Touch в следующий раз вычистит метки с вышедшим сроком.
	sweepAt time.Time
	procs   map[string]push.ProcessStats
}

// markKey — ключ метки. Приватная и публичная части канала — два разных ключа
// одного пространства: клиент спрашивает присутствие тем идентификатором,
// который знает, и оба обязаны отвечать одинаково.
type markKey struct {
	tenant string
	public bool
	id     channel.ID
}

func NewPresence(o PresenceOptions) *Presence {
	p := &Presence{
		now:   o.Now,
		ttl:   o.OnlineTTL + o.OnlineDelta,
		log:   o.Logger,
		marks: map[markKey]time.Time{},
		procs: map[string]push.ProcessStats{},
	}
	if p.now == nil {
		p.now = time.Now
	}
	if o.OnlineTTL <= 0 {
		p.ttl = defaultOnlineTTL + o.OnlineDelta
	}
	if o.OnlineDelta <= 0 {
		p.ttl += defaultOnlineDelta
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	return p
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// порт, не зная, есть ли за ним соединение.
func (p *Presence) Close() error { return nil }

// Ping отвечает на вопрос /readyz о доступности порта: присутствие в памяти
// недоступным не бывает.
func (p *Presence) Ping(context.Context) error { return nil }

// Touch помечает обе части каждого канала подписки (ADR-0009, FR-39).
func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.sweepLocked(now)
	until := now.Add(p.ttl)
	for _, ref := range rcpt {
		for _, k := range markKeys(tenant, ref) {
			p.marks[k] = until
		}
	}
	return nil
}

// sweepLocked удаляет метки с вышедшим сроком, но не чаще раза в срок жизни
// метки. Метки ставит только Touch, а читатель протухшую просто не считает
// живой: без вычистки карта росла бы на каждый канал, который процесс когда
// бы то ни было видел, — а каналы клиентов Bitrix сменяются (СК-341). Метка
// живёт после срока не дольше ещё одного срока. Вызывается только под mu.
func (p *Presence) sweepLocked(now time.Time) {
	if now.Before(p.sweepAt) {
		return
	}
	for k, until := range p.marks {
		if !until.After(now) {
			delete(p.marks, k)
		}
	}
	p.sweepAt = now.Add(p.ttl)
}

// Online отвечает по каждому каналу в порядке запроса. Канал с обеими частями
// считается онлайн, если жива хоть одна из них: части — не разные каналы, а
// два имени одного.
func (p *Presence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	out := make([]bool, 0, len(rcpt))
	for _, ref := range rcpt {
		alive := false
		for _, k := range markKeys(tenant, ref) {
			if until, ok := p.marks[k]; ok && until.After(now) {
				alive = true
			}
		}
		out = append(out, alive)
	}
	return out, nil
}

// PublishStats сохраняет запись процесса, проставляя ей время по часам
// драйвера: по нему же запись потом признают мёртвой, и брать его из двух
// разных источников нельзя.
func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	s.At = p.now()
	// Карты счётчиков в запись переходят копией: драйвер в памяти, в отличие от
	// Redis и SQL, не сериализует запись, и без копии вызывающий и читатели
	// делили бы одни и те же карты (СК-342).
	s.Daily = cloneDaily(s.Daily)
	p.procs[s.UID] = s
	return nil
}

// Processes отдаёт живые записи, вычищая мёртвые прямо на чтении (FR-40).
// Порядок — по uid: у выдачи /server-stat/ порядок контрактом не задан, а
// устойчивый ответ читать и сравнивать проще, чем случайный.
func (p *Presence) Processes(ctx context.Context) ([]push.ProcessStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	live, dead := p.liveProcesses()
	// Запись о вычистке — после снятия mu: обработчик журнала — чужой код, и
	// под замком он держал бы Touch и Online на время вывода (CON-08, СК-343).
	for _, s := range dead {
		p.log.Info("запись мёртвого процесса вычищена", slog.String("uid", s.UID), slog.Time("at", s.At))
	}
	slices.SortFunc(live, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return live, nil
}

// liveProcesses отдаёт живые записи копиями (карты счётчиков — свои у каждого
// вызова, СК-342) и вычищенные мёртвые.
func (p *Presence) liveProcesses() (live, dead []push.ProcessStats) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	live = make([]push.ProcessStats, 0, len(p.procs))
	for uid, s := range p.procs {
		if s.At.Add(p.ttl).After(now) {
			s.Daily = cloneDaily(s.Daily)
			live = append(live, s)
			continue
		}
		delete(p.procs, uid)
		dead = append(dead, s)
	}
	return live, dead
}

// cloneDaily копирует карты суточных счётчиков; nil остаётся nil.
func cloneDaily(d push.DailyStats) push.DailyStats {
	return push.DailyStats{Requests: maps.Clone(d.Requests), Messages: maps.Clone(d.Messages)}
}

// RemoveStats снимает запись процесса uid (П6-17): штатно остановленный
// процесс уходит из выдачи сразу. Записи нет — не отказ.
func (p *Presence) RemoveStats(ctx context.Context, uid string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.procs, uid)
	return nil
}

// markKeys — ключи метки одного канала: приватный, публичный или оба.
func markKeys(tenant string, ref channel.Ref) []markKey {
	keys := make([]markKey, 0, 2)
	if !ref.Private.IsZero() {
		keys = append(keys, markKey{tenant: tenant, id: ref.Private})
	}
	if ref.HasPublic {
		keys = append(keys, markKey{tenant: tenant, public: true, id: ref.Public})
	}
	return keys
}
