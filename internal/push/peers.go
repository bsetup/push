package push

import (
	"context"
	"log/slog"
	"sync"
)

type peerKnowledge struct {
	mu sync.Mutex

	// known означает чтение со своей записью процесса.
	known  bool
	others int

	frozen bool

	// Чтение через разрыв недостоверно: тот же сбой мог стереть реестр.
	// generation не позволяет ему изменить знание.
	generation uint64
}

type reading struct {
	generation uint64
	clean      bool
}

func (p *peerKnowledge) begin() reading {
	p.mu.Lock()
	defer p.mu.Unlock()
	return reading{generation: p.generation, clean: !p.frozen}
}

func (p *peerKnowledge) observe(r reading, others int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.clean || p.generation != r.generation {
		return
	}
	p.known, p.others = true, others
}

func (p *peerKnowledge) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = true
	p.generation++
}

func (p *peerKnowledge) thaw() (known bool, others int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = false
	return p.known, p.others
}

type census struct {
	own    bool
	others int
}

func (c *Core) takeCensus(ctx context.Context) (census, error) {
	procs, err := c.presence.Processes(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverPresence, presenceOpProcesses)
		return census{}, err
	}
	var r census
	for _, p := range procs {
		if p.UID == c.origin {
			r.own = true
		} else {
			r.others++
		}
	}
	return r, nil
}

// RefreshPeers вызывается после публикации своей записи: её отсутствие
// указывает на возможную потерю реестра.
func (c *Core) RefreshPeers(ctx context.Context) {
	began := c.peers.begin()
	r, err := c.takeCensus(ctx)
	switch {
	case err != nil:
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "peers",
			"реестр процессов не прочитан: знание о других инстансах не обновлено", slog.Any("error", err))
	case !r.own:
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "peers-own",
			"реестр процессов прочитан без записи этого процесса сразу после её публикации: "+
				"знание о других инстансах не обновлено", slog.Int("instances", r.others))
	default:
		c.peers.observe(began, r.others)
	}
}

func (c *Core) resync(ctx context.Context) {
	known, before := c.peers.thaw()
	reason, attrs := c.resyncReason(ctx, known, before)
	if reason == "" {
		c.log.Info("подписка на шину восстановлена после разрыва; других инстансов в реестре процессов нет — " +
			"пропущенных конвертов нет, соединения не закрываются")
		return
	}
	attrs = append([]slog.Attr{slog.Int("connections", c.hub.Resync()), slog.String("reason", reason)}, attrs...)
	c.log.LogAttrs(ctx, slog.LevelWarn,
		"подписка на шину восстановлена после разрыва: локальные соединения закрыты, клиенты докачают пропущенное", attrs...)
}

// resyncReason возвращает пустую строку, когда процесс доказанно один.
func (c *Core) resyncReason(ctx context.Context, known bool, before int) (string, []slog.Attr) {
	now, err := c.takeCensus(ctx)
	switch {
	case err != nil:
		return "реестр процессов не прочитан", []slog.Attr{slog.Any("error", err)}
	case now.others > 0:
		return "в реестре процессов другие инстансы", []slog.Attr{slog.Int("instances", now.others)}
	case !now.own:
		return "в реестре процессов нет записи этого процесса: реестр мог быть стёрт тем же сбоем", nil
	case !known:
		return "реестр процессов до разрыва не прочитан: одиночество не доказано", nil
	case before > 0:
		return "другие инстансы были в реестре до разрыва", []slog.Attr{slog.Int("instances_before", before)}
	}
	return "", nil
}
