package sqldb

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"bsetup-push/internal/channel"
)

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
		// Общий срок позволяет обойти устаревший MySQL VALUES(col).
		args = append(args, until)
	}

	stmt := `INSERT INTO presence_marks (tenant, kind, channel, expires_at) VALUES ` +
		strings.Join(rows, ", ") + p.d.renewExpiry
	if _, err := p.db.ExecContext(ctx, p.d.bind(stmt), args...); err != nil {
		return fmt.Errorf("отметка присутствия арендатора %q: %w", tenant, err)
	}

	p.sweep(ctx)
	return nil
}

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
		WHERE tenant = ? AND expires_at > ? AND (kind, channel) IN (` +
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

	// Порядок строк СУБД не совпадает с позиционным порядком запроса.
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

type mark struct {
	kind    string
	channel string
}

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

// PostgreSQL запрещает обновлять одну строку дважды в одном INSERT.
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
