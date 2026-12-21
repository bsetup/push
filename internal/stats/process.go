package stats

import (
	"context"
	"errors"
	"fmt"

	"bsetup-push/internal/push"
)

// Операции порта присутствия в метке op у счётчика отказов драйверов: их
// зовёт эта половина пакета, метки каналов и чтение реестра процессов — ядро.
const (
	presenceOpPublishStats = "publish_stats"
	presenceOpRemoveStats  = "remove_stats"
)

// errNoPresence — у процесса не задан порт присутствия (ProcessOptions.Presence):
// публиковать и снимать запись некуда.
var errNoPresence = errors.New("порт присутствия не подключён")

// Presence — та часть порта присутствия, что нужна статистике: опубликовать
// свою запись и снять её. Интерфейс объявлен здесь, у потребителя
// (docs/development/style.md §4), и содержит только эти два метода: метки каналов и
// чтение реестра процессов статистике не нужны.
type Presence interface {
	PublishStats(ctx context.Context, s push.ProcessStats) error
	RemoveStats(ctx context.Context, uid string) error
}

// ProcessOptions — из чего собирается запись процесса. Неизменные свойства
// приходят значениями, изменчивые — источниками: число каналов спрашивается у
// реестра соединений на каждый снимок, соединения — у счётчиков.
type ProcessOptions struct {
	// UID — <hostname>-<pid>-<nonce>, идентификатор процесса (ADR-0019).
	UID string
	PID int
	// Version — версия сборки (NFR-30).
	Version string
	// ClusterMode — эффективный Bus не local.
	ClusterMode bool

	Counters *Counters
	// Channels — число каналов с локальными подписчиками (hub.Channels).
	// Функцией: число каналов меняется между снимками.
	Channels func() int
	Presence Presence

	// Metrics — метрики процесса, конкретным типом: Process живёт в одном
	// пакете с Metrics, а остальные потребители объявляют свои узкие
	// интерфейсы (docs/development/style.md §4).
	Metrics *Metrics
}

// Process — запись одного процесса: её сборка, публикация в реестре
// процессов и снятие оттуда (FR-40).
type Process struct {
	uid         string
	pid         int
	version     string
	clusterMode bool
	counters    *Counters
	channels    func() int
	presence    Presence
	metrics     *Metrics
}

func NewProcess(o ProcessOptions) *Process {
	p := &Process{
		uid:         o.UID,
		pid:         o.PID,
		version:     o.Version,
		clusterMode: o.ClusterMode,
		counters:    o.Counters,
		channels:    o.Channels,
		presence:    o.Presence,
		metrics:     o.Metrics,
	}
	if p.counters == nil {
		p.counters = NewCounters()
	}
	if p.channels == nil {
		p.channels = func() int { return 0 }
	}
	return p
}

// Snapshot — запись процесса на этот момент. Время публикации в ней не
// проставляется: его ставит драйвер присутствия своими часами, и по ним же
// потом судит, жива ли запись (ADR-0025).
func (p *Process) Snapshot() push.ProcessStats {
	websockets, pollings := p.counters.Connections()
	return push.ProcessStats{
		UID:         p.uid,
		PID:         p.pid,
		Version:     p.version,
		Channels:    p.channels(),
		Websockets:  websockets,
		Pollings:    pollings,
		ClusterMode: p.clusterMode,
	}
}

// Publish кладёт текущий снимок в реестр процессов. Вызывается циклом
// процесса: сам по себе пакет ничего не публикует.
func (p *Process) Publish(ctx context.Context) error {
	if p.presence == nil {
		return errNoPresence
	}
	if err := p.presence.PublishStats(ctx, p.Snapshot()); err != nil {
		p.failed(presenceOpPublishStats)
		return fmt.Errorf("публикация записи процесса %q: %w", p.uid, err)
	}
	return nil
}

// Remove снимает запись процесса из реестра процессов на штатной остановке,
// чтобы процесс ушёл из реестра сразу, а не через online_ttl + online_delta.
func (p *Process) Remove(ctx context.Context) error {
	if p.presence == nil {
		return errNoPresence
	}
	if err := p.presence.RemoveStats(ctx, p.uid); err != nil {
		p.failed(presenceOpRemoveStats)
		return fmt.Errorf("снятие записи процесса %q: %w", p.uid, err)
	}
	return nil
}

// failed считает отказ порта присутствия. Metrics может быть nil: запись
// процесса собирается и без метрик, а проверка на nil проще пустой реализации
// там, где вызовов два.
func (p *Process) failed(op string) {
	if p.metrics != nil {
		p.metrics.DriverFailed(DriverPresence, op)
	}
}
