package sqldb

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"bsetup-push/internal/channel"
)

// Метки присутствия каналов (ADR-0009, FR-39): отметка, ответ «онлайн ли» и
// уборка протухших. Сборка драйвера — в presence.go, реестр процессов — в
// processes.go.

// Touch помечает обе части каждого канала подписки (ADR-0009, FR-39). Все
// метки одного вызова уходят одним запросом: у соединения каналов бывает
// несколько, и запрос на каждую метку отдельно стоил бы стольких же обращений
// к СУБД.
func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	marks := markKeys(rcpt)
	if len(marks) == 0 {
		return nil
	}
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return fmt.Errorf("отметка присутствия арендатора %q: %w", tenant, err)
	}
	defer cancel()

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
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("чтение присутствия арендатора %q: %w", tenant, err)
	}
	defer cancel()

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

// markKeys — метки всех каналов подписки, каждая по разу. Элементы,
// совпадающие одной частью — P:U1/P:U2, P:U/P, Pa:U/Pb:U, — дают одну метку
// дважды, а ядро убирает только одинаковые элементы целиком (ADR-0037):
// PostgreSQL отвергает INSERT … ON CONFLICT DO UPDATE, затрагивающий одну
// строку дважды, и отметка такой подписки отказывала бы (аудит П5-21).
func markKeys(rcpt []channel.Ref) []mark {
	marks := make([]mark, 0, 2*len(rcpt))
	seen := make(map[mark]struct{}, 2*len(rcpt))
	for _, ref := range rcpt {
		for _, m := range refMarks(ref) {
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			marks = append(marks, m)
		}
	}
	return marks
}
