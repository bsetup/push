package stats

import (
	"context"
	"errors"
	"fmt"

	"bsetup-push/internal/push"
)

const (
	presenceOpPublishStats = "publish_stats"
	presenceOpRemoveStats  = "remove_stats"
)

var errNoPresence = errors.New("порт присутствия не подключён")

type Presence interface {
	PublishStats(ctx context.Context, s push.ProcessStats) error
	RemoveStats(ctx context.Context, uid string) error
}

type ProcessOptions struct {
	UID string
	PID int

	Version string
	// ClusterMode — эффективный Bus не local.
	ClusterMode bool

	Counters *Counters
	// Channels — число каналов с локальными подписчиками.
	Channels func() int
	Presence Presence

	Metrics *Metrics
}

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

// Snapshot не задаёт время: его проставляет драйвер своими часами,
// которыми оценивает живость записи (ADR-0025).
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

func (p *Process) failed(op string) {
	if p.metrics != nil {
		p.metrics.DriverFailed(DriverPresence, op)
	}
}
