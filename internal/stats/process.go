package stats

import (
	"context"
	"errors"
	"fmt"

	"bsetup-push/internal/push"
)

// Операции порта присутствия в метке op у счётчика отказов драйверов: их
// зовёт эта половина пакета, метки каналов — ядро.
const (
	presenceOpPublishStats = "publish_stats"
	presenceOpProcesses    = "processes"
	presenceOpRemoveStats  = "remove_stats"
)

// errNoPresence — у процесса не задан реестр присутствия (ProcessOptions.Presence):
// публиковать, снимать и читать запись нечего.
var errNoPresence = errors.New("реестр присутствия не подключён")

// Presence — та часть порта присутствия, что нужна статистике: опубликовать
// свою запись и прочитать записи всех живых. Интерфейс объявлен здесь, у
// потребителя, и от полного push.Presence отличается сознательно — метки
// каналов статистике не нужны вовсе (NFR-08).
type Presence interface {
	PublishStats(ctx context.Context, s push.ProcessStats) error
	Processes(ctx context.Context) ([]push.ProcessStats, error)
	RemoveStats(ctx context.Context, uid string) error
}

// ProcessOptions — из чего собирается запись процесса. Неизменные свойства
// приходят значениями, изменчивые — источниками: число каналов спрашивается у
// реестра соединений на каждый снимок, счётчики — у себя же.
type ProcessOptions struct {
	// UID — <hostname>-<pid>-<nonce>, идентификатор процесса (ADR-0019).
	UID string
	PID int
	// Version — версия сборки (NFR-30).
	Version string
	// ClusterMode — эффективный Bus не local (docs/compatibility.md §9.2).
	ClusterMode bool
	// Limits — действующие лимиты процесса в том составе, в каком их видит
	// клиент. Процессные, а не поарендные: запись описывает процесс (ADR-0026).
	Limits push.StatsLimits

	Counters *Counters
	// Channels — число каналов с локальными подписчиками (hub.Channels).
	// Функцией, а не значением: реестр соединений меняется каждую секунду.
	Channels func() int
	Presence Presence

	// Metrics — метрики процесса. Здесь это конкретный тип, а не интерфейс, в
	// отличие от прочих потребителей: они бы замкнули импорт в цикл, а метрики
	// живут в этом же пакете.
	Metrics *Metrics
}

// Process — статистика одного процесса: сборка своей записи, её публикация в
// реестре присутствия и выдача записей всех живых (FR-40).
type Process struct {
	uid         string
	pid         int
	version     string
	clusterMode bool
	limits      push.StatsLimits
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
		limits:      o.Limits,
		counters:    o.Counters,
		channels:    o.Channels,
		presence:    o.Presence,
		metrics:     o.Metrics,
	}
	if p.counters == nil {
		p.counters = NewCounters(CountersOptions{})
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
		Limits:      p.limits,
		Daily:       p.counters.Daily(),
	}
}

// Publish кладёт текущий снимок в реестр присутствия. Вызывается циклом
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

// Remove снимает запись процесса из реестра присутствия — на штатной
// остановке, чтобы процесс ушёл из /server-stat/ сразу, а не через
// online_ttl + online_delta (П6-17).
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

// JSON — тело ответа GET /server-stat/ и команды serverStats: массив записей
// живых процессов (docs/compatibility.md §9.2). Отказ реестра не превращается в
// пустой массив: недоступное присутствие — это ровно тот случай, ради которого
// на /server-stat/ и смотрят.
func (p *Process) JSON(ctx context.Context) (string, error) {
	if p.presence == nil {
		return "", errNoPresence
	}
	living, err := p.presence.Processes(ctx)
	if err != nil {
		p.failed(presenceOpProcesses)
		return "", fmt.Errorf("чтение живых процессов: %w", err)
	}
	return encode(living)
}

// failed считает отказ реестра присутствия. Метрик может не быть вовсе:
// собирать запись процесса умеет и пакет без наблюдаемости, а проверка на nil
// дешевле пустой реализации там, где вызовов два.
func (p *Process) failed(op string) {
	if p.metrics != nil {
		p.metrics.DriverFailed(DriverPresence, op)
	}
}
