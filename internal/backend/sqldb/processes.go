package sqldb

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"bsetup-push/internal/push"
)

// Реестр процессов (FR-40): запись этого процесса и выдача живых с вычисткой
// мёртвых. Читают его восстановление шины (ADR-0044) и inspect -processes.
// Метки присутствия каналов — в marks.go.

// PublishStats публикует запись этого процесса, проставляя ей время по часам
// драйвера: по нему же запись потом признают мёртвой, и брать его из двух
// разных источников нельзя. Время лежит и отдельной колонкой — по ней идёт
// вычистка мёртвых, а разбирать ради неё JSON каждой записи незачем.
func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return fmt.Errorf("публикация записи процесса %q: %w", s.UID, err)
	}
	defer cancel()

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
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("чтение записей процессов: %w", err)
	}
	defer cancel()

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
	// Подключение на чтение мёртвых не вычищает: inspect ничего не меняет
	// (ADR-0041), а запись мёртвой останется до уборки работающим процессом.
	if !p.db.pool.ReadOnly {
		if p.processPause != nil && len(dead) > 0 {
			p.processPause(dead)
		}
		p.forget(ctx, dead)
	}

	// Порядок — по uid: порядок выдачи порт не задаёт, а устойчивый ответ
	// читать и сравнивать проще, чем случайный.
	slices.SortFunc(out, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return out, nil
}

// RemoveStats снимает запись процесса uid: штатно остановленный
// процесс уходит из выдачи сразу. Записи нет — не отказ.
func (p *Presence) RemoveStats(ctx context.Context, uid string) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return fmt.Errorf("снятие записи процесса %q: %w", uid, err)
	}
	defer cancel()
	if _, err := p.db.ExecContext(ctx, p.d.bind(`DELETE FROM presence_processes WHERE uid = ?`), uid); err != nil {
		return fmt.Errorf("снятие записи процесса %q: %w", uid, err)
	}
	return nil
}

// forget убирает мёртвые записи процессов. Отказ уборки не отменяет ответ:
// выдача уже собрана, а неубранная запись мёртвой и останется.
//
// Порог протухания пересчитывается на момент удаления, а не выборки: запись,
// переизданная между чтением и уборкой, снова свежая, и сносить её по одному
// uid нельзя (FR-40). Плата за условие — битая, но свежая запись не вычищается
// сразу: её заменит следующая публикация, а без неё колонка at однажды
// перейдёт порог, и уборка заберёт запись по возрасту.
func (p *Presence) forget(ctx context.Context, dead []string) {
	if len(dead) == 0 {
		return
	}

	deadline := p.now().Add(-p.ttl).UnixNano()
	args := make([]any, len(dead)+1)
	args[0] = deadline
	for i, uid := range dead {
		args[i+1] = uid
	}
	stmt := `DELETE FROM presence_processes WHERE at <= ? AND uid IN (?` + // склеиваются только placeholders
		strings.Repeat(", ?", len(dead)-1) + `)`
	if _, err := p.db.ExecContext(ctx, p.d.bind(stmt), args...); err != nil {
		p.log.Error("мёртвые записи процессов не вычищены",
			slog.Int("processes", len(dead)), slog.Any("error", err))
		return
	}
	p.log.Info("записи мёртвых процессов вычищены", slog.Any("uids", dead))
}
