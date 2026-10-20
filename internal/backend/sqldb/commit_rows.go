package sqldb

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Строки партии и их запись многострочными INSERT: на партию — по выражению
// на таблицу (и на порцию, если строк много), а не по выражению на сообщение,
// — иначе каждое сообщение платило бы сетевым кругом до СУБД (П5-20).

const (
	// rowsPerStatement — строк в одном многострочном INSERT: четыре колонки на
	// строку держат число плейсхолдеров далеко от предела протокола (65 535 у
	// обоих диалектов).
	rowsPerStatement = 1000

	// bytesPerStatement — тел в одном INSERT сообщений: сумма держится далеко
	// от max_allowed_packet MySQL (64 МиБ по умолчанию, у старых установок —
	// 4 МиБ). Сообщение крупнее идёт своим выражением — как шло и раньше.
	bytesPerStatement = 1 << 20
)

// message — строка таблицы messages.
type message struct {
	mid       string
	body      []byte
	expiresAt int64
}

// ref — строка индекса канала: ключ и mid.
type ref struct {
	key indexKey
	mid string
}

// batchRows — строки партии по таблицам.
type batchRows struct {
	messages []message
	refs     []ref
	// activity — mid последней записи партии в каждый канал, по порядку ключа:
	// тем же порядком блокировки берёт сборщик мусора (ADR-0036).
	activity []ref
}

// draftKeys раскладывает получателей каждого черновика по ключам индекса до
// начала транзакции. Канал, названный получателем дважды, второй ссылки не
// получает — семантика множества, как у ZADD оригинала.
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

// rows собирает строки партии. Сообщения без срока (FR-28) и без получателей
// mid получили, но в историю не попадают — как у оригинала.
func (s *Store) rows(ids []protocol.MessageID, drafts []push.Draft, keys [][]indexKey) (batchRows, error) {
	var out batchRows
	last := map[indexKey]string{}
	for i, d := range drafts {
		if d.Message.GetExpiry() == 0 || len(keys[i]) == 0 {
			continue
		}
		body, expiresAt, err := s.encode(ids[i], d.Message)
		if err != nil {
			return batchRows{}, err
		}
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

// insert пишет строки партии: тела, реестр активности, ссылки. Реестр — раньше
// ссылок и в порядке ключа: сборщик мусора берёт блокировки в том же порядке —
// сначала строку реестра, затем ссылки её канала, — и две транзакции не
// встречаются крест-накрест.
//
// Тело вставляется без «пропустить, если есть»: mid только что выдан, и
// совпадение с уже лежащей строкой означает откатившийся счётчик — молча
// оставить чужое тело под новым mid хуже, чем отказать.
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
		if err := s.execRows(ctx, tx, `INSERT INTO messages (tenant, mid, body, expires_at) VALUES `, end-start, "", args); err != nil {
			return fmt.Errorf("запись тел партии арендатора %q: %w", tenant, err)
		}
		start = end
	}
	if err := s.fault("тела"); err != nil {
		return err
	}
	if err := s.insertRefs(ctx, tx, tenant, `INSERT INTO channel_activity (tenant, public, channel, last_mid) VALUES `,
		rows.activity, s.d.touchChannels); err != nil {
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

// fault — шов теста commitFault.
func (s *Store) fault(stage string) error {
	if s.commitFault == nil {
		return nil
	}
	return s.commitFault(stage)
}

// insertRefs пишет строки вида (арендатор, пространство, канал, mid) порциями.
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

// execRows исполняет многострочный INSERT из n строк по четыре значения.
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

// compareKeys — порядок ключей индекса: пространство, затем канал.
func compareKeys(a, b indexKey) int {
	return cmp.Or(cmp.Compare(a.publicFlag(), b.publicFlag()), strings.Compare(a.channel, b.channel))
}

// encode — хранимое представление сообщения и его срок: свой mid, секунды mid
// в created (других часов у сообщения нет, ADR-0002) и срок, срезанный
// потолком message_ttl (FR-29). Срок жизни отсчитывается от времени mid.
func (s *Store) encode(id protocol.MessageID, msg *pb.OutgoingMessage) ([]byte, int64, error) {
	expiry := min(msg.GetExpiry(), s.messageTTLSeconds)
	body, err := proto.Marshal(&pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    msg.GetBody(),
		Expiry:  expiry,
		Created: uint32(id.Created().Unix()), //nolint:gosec // секунды mid помещаются в uint32 до 2106 года, как и fixed32 схемы
		Sender:  msg.GetSender(),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("кодирование сообщения %s: %w", id, err)
	}
	return body, id.Created().Add(time.Duration(expiry) * time.Second).Unix(), nil
}
