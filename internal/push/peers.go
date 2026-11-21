package push

import (
	"context"
	"log/slog"
	"sync"
)

// Решение после разрыва подписки на шину, пропущенного за который драйвер не
// дочитал, — отметки Resync (ADR-0044; дочитанное разбирает replay.go).
// Конверты, опубликованные другими инстансами за разрыв, этому процессу не
// пришли и не придут — шина их не сохранила или непрерывность потока не
// доказана, — и докачать их клиенты могут, только переподключившись:
// соединения снимаются (WebSocket — 1012, long-polling — 304 со своим
// курсором). Оставить их можно лишь там, где пропускать было нечего: у
// процесса, доказанно единственного в кластере (режим single: шина redis при
// одном инстансе). Без доказательства — снимать: лишняя докачка дешевле молча
// потерянных конвертов.
//
// Доказательство — реестр процессов (Presence.Processes, тот же, что печатает
// inspect -processes), прочитанный дважды: до разрыва и после. Реестр живёт в том
// же Redis, что и шина, и сбой, порвавший подписку, мог его стереть
// (перезапуск без персистентности) или дать записям истечь (сбой дольше
// online_ttl + online_delta). Поэтому:
//
//   - до разрыва ядро помнит последнее надёжное чтение — со своей записью
//     процесса; читает реестр после каждой публикации своей записи (раз в
//     online_ttl), а с отметки Broken до восстановления (Resync или
//     Resumed) чтения знания не меняют — как и чтения, застигнутые
//     разрывом или восстановлением (поколения знания);
//   - после разрыва процесс один, только если сейчас реестр прочитан, своя
//     запись в нём есть, других нет — и других не было до разрыва.

// peerKnowledge — что ядро знает о других инстансах по реестру процессов.
type peerKnowledge struct {
	mu sync.Mutex

	// known — было надёжное чтение реестра (со своей записью); others —
	// сколько других живых процессов было при последнем таком чтении.
	known  bool
	others int

	// frozen — подписка на шину в разрыве: знание — то, что было до него.
	frozen bool

	// generation растёт на каждом разрыве. Чтение реестра меняет знание,
	// только если началось вне разрыва и поколение за время чтения не
	// менялось: чтение, застигнутое разрывом, могло прочитать реестр, уже
	// стёртый тем же сбоем, а начатое в разрыве — тем более.
	generation uint64
}

// reading — поколение знания к началу чтения реестра и признак, что чтение
// началось вне разрыва.
type reading struct {
	generation uint64
	clean      bool
}

// begin отмечает начало чтения реестра.
func (p *peerKnowledge) begin() reading {
	p.mu.Lock()
	defer p.mu.Unlock()
	return reading{generation: p.generation, clean: !p.frozen}
}

// observe запоминает надёжное чтение реестра r, если оно началось вне
// разрыва и разрыва с тех пор не было.
func (p *peerKnowledge) observe(r reading, others int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.clean || p.generation != r.generation {
		return
	}
	p.known, p.others = true, others
}

// freeze отмечает разрыв подписки: чтения, начатые до него и после, знания
// не меняют.
func (p *peerKnowledge) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = true
	p.generation++
}

// thaw снимает отметку разрыва и отдаёт знание, каким оно было до него.
func (p *peerKnowledge) thaw() (known bool, others int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = false
	return p.known, p.others
}

// census — одно чтение реестра процессов глазами этого процесса.
type census struct {
	own    bool // запись этого процесса в реестре есть
	others int  // живых записей других процессов
}

// takeCensus читает реестр процессов; отказ чтения считает метрика.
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

// RefreshPeers читает реестр процессов и запоминает, есть ли в нём другие
// инстансы. Зовётся после каждой публикации собственной записи процесса
// (internal/app): своя запись тогда в реестре заведомо есть, и чтение без
// неё — признак стёртого реестра, а не знание. В разрыве подписки на шину
// чтение знания не меняет.
func (c *Core) RefreshPeers(ctx context.Context) {
	began := c.peers.begin()
	r, err := c.takeCensus(ctx)
	switch {
	case err != nil:
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "peers",
			"реестр процессов не прочитан: знание о других инстансах не обновлено", slog.Any("error", err))
	case !r.own:
		// Своя запись только что опубликована, а в реестре её нет: реестр,
		// вероятно, стёрт между публикацией и чтением. Такое чтение ничего
		// не доказывает, но и молчать о нём нельзя (NFR-13).
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "peers-own",
			"реестр процессов прочитан без записи этого процесса сразу после её публикации: "+
				"знание о других инстансах не обновлено", slog.Int("instances", r.others))
	default:
		c.peers.observe(began, r.others)
	}
}

// resync решает, снимать ли локальные соединения после восстановления
// подписки на шину, и снимает их.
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

// resyncReason — почему соединения снимаются; пустая строка — процесс
// доказанно один, и снимать нечего.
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
