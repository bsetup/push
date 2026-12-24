package sqldb

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

const (
	// rowsPerStatement держит число параметров ниже предела протокола 65535.
	rowsPerStatement = 1000

	// bytesPerStatement ограничивает размер INSERT относительно max_allowed_packet MySQL.
	bytesPerStatement = 1 << 20
)

type message struct {
	mid       string
	body      []byte
	expiresAt int64
}

type ref struct {
	key indexKey
	mid string
}

type batchRows struct {
	messages []message
	refs     []ref

	activity []ref
}

func draftKeys(drafts []push.Draft) ([][]indexKey, error) {
	keys := make([][]indexKey, len(drafts))
	for i, d := range drafts {
		if d.Message == nil {
			return nil, fmt.Errorf("черновик №%d партии без сообщения", i+1)
		}
		k, err := indexKeys(d.Rcpt)
		if err != nil {
			return nil, fmt.Errorf("черновик №%d партии: %w", i+1, err)
		}
		slices.SortFunc(k, compareKeys)
		keys[i] = slices.Compact(k)
	}
	return keys, nil
}

func (s *Store) rows(ids []protocol.MessageID, drafts []push.Draft, keys [][]indexKey) (batchRows, error) {
	var out batchRows
	last := map[indexKey]string{}
	for i, d := range drafts {
		if d.Message.GetExpiry() == 0 || len(keys[i]) == 0 {
			continue
		}
		expiry := min(d.Message.GetExpiry(), s.messageTTLSeconds)
		body, err := protocol.EncodeIssued(ids[i], d.Message, expiry)
		if err != nil {
			return batchRows{}, err
		}
		expiresAt := ids[i].Created().Add(time.Duration(expiry) * time.Second).Unix()
		mid := ids[i].String()
		out.messages = append(out.messages, message{mid: mid, body: body, expiresAt: expiresAt})
		for _, k := range keys[i] {
			out.refs = append(out.refs, ref{key: k, mid: mid})
			last[k] = mid
		}
	}
	for k, mid := range last {
		out.activity = append(out.activity, ref{key: k, mid: mid})
	}
	slices.SortFunc(out.activity, func(a, b ref) int { return compareKeys(a.key, b.key) })
	return out, nil
}

// insert берёт блокировки реестра и ссылок в порядке сборщика (ADR-0036).
// Дубликат mid означает откат счётчика: существующее тело нельзя молча
// оставить под вновь выданным идентификатором.
func (s *Store) insert(ctx context.Context, tx *sql.Tx, tenant string, rows batchRows) error {
	for start := 0; start < len(rows.messages); {
		end, size := start, 0
		for end < len(rows.messages) && end-start < rowsPerStatement &&
			(end == start || size+len(rows.messages[end].body) <= bytesPerStatement) {
			size += len(rows.messages[end].body)
			end++
		}
		args := make([]any, 0, 4*(end-start))
		for _, m := range rows.messages[start:end] {
			args = append(args, tenant, m.mid, m.body, m.expiresAt)
		}
		if err := s.execRows(
			ctx,
			tx,
			`INSERT INTO messages (tenant, mid, body, expires_at) VALUES `,
			end-start,
			"",
			args,
		); err != nil {
			return fmt.Errorf("запись тел партии арендатора %q: %w", tenant, err)
		}
		start = end
	}
	if err := s.fault("тела"); err != nil {
		return err
	}
	if err := s.insertRefs(ctx, tx, tenant, `INSERT INTO channel_activity (tenant, public, channel, last_mid) VALUES `,
		rows.activity, s.d.touchChannel); err != nil {
		return fmt.Errorf("отметка активности каналов партии арендатора %q: %w", tenant, err)
	}
	if err := s.fault("реестр"); err != nil {
		return err
	}
	if err := s.insertRefs(ctx, tx, tenant, `INSERT INTO channel_index (tenant, public, channel, mid) VALUES `,
		rows.refs, s.d.ignore("tenant")); err != nil {
		return fmt.Errorf("запись ссылок партии арендатора %q: %w", tenant, err)
	}
	return nil
}

func (s *Store) fault(stage string) error {
	if s.commitFault == nil {
		return nil
	}
	return s.commitFault(stage)
}

func (s *Store) insertRefs(ctx context.Context, tx *sql.Tx, tenant, head string, refs []ref, tail string) error {
	for start := 0; start < len(refs); start += rowsPerStatement {
		part := refs[start:min(start+rowsPerStatement, len(refs))]
		args := make([]any, 0, 4*len(part))
		for _, r := range part {
			args = append(args, tenant, r.key.publicFlag(), r.key.channel, r.mid)
		}
		if err := s.execRows(ctx, tx, head, len(part), tail, args); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) execRows(ctx context.Context, tx *sql.Tx, head string, n int, tail string, args []any) error {
	var b strings.Builder
	b.Grow(len(head) + 14*n + len(tail))
	b.WriteString(head)
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(?, ?, ?, ?)")
	}
	b.WriteString(tail)
	_, err := tx.ExecContext(ctx, s.d.bind(b.String()), args...)
	return err
}

func compareKeys(a, b indexKey) int {
	return cmp.Or(cmp.Compare(a.publicFlag(), b.publicFlag()), strings.Compare(a.channel, b.channel))
}
