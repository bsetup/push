package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Commit хранит тело без mid и created: скрипт выдаёт их,
// а Since восстанавливает по ключу тела.
func (s *Store) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	if len(drafts) == 0 {
		return nil, nil
	}
	keys, args, err := s.commitArgs(tenant, drafts)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer cancel()
	s.note(tenant)

	raw, err := s.commit.Run(ctx, onceScripter{s.client}, keys, args...).Result()
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, classify(err))
	}
	sec, first, err := scriptAnswer(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: запись партии арендатора %q: %w", push.ErrUncertain, tenant, err)
	}
	ids, err := protocol.IssueRange(sec, first, len(drafts))
	if err != nil {
		return nil, fmt.Errorf("%w: выдача mid арендатору %q: %w", push.ErrUncertain, tenant, err)
	}
	return ids, nil
}

// commitArgs исключает повторные ссылки на канал, как ZADD оригинала.
// Сообщения без срока или получателей получают mid, но не записываются.
func (s *Store) commitArgs(tenant string, drafts []push.Draft) ([]string, []any, error) {
	token, err := callToken()
	if err != nil {
		return nil, nil, err
	}
	keys := []string{
		s.counterKey(tenant), s.bodyRegistryKey(tenant), s.channelRegistryKey(tenant), s.callKey(tenant, token),
	}
	args := []any{
		s.midSecond(), s.now().Unix(), s.channelTTL.Milliseconds(), s.bodyKey(tenant, ""), len(drafts),
		max(time.Second, 2*s.pool.opTimeout).Milliseconds(), s.registryTTL().Milliseconds(),
	}
	slot := map[string]int{}
	for i, d := range drafts {
		if d.Message == nil {
			return nil, nil, fmt.Errorf("черновик №%d партии без сообщения", i+1)
		}
		refs, err := indexKeys(d.Rcpt)
		if err != nil {
			return nil, nil, fmt.Errorf("черновик №%d партии: %w", i+1, err)
		}
		if d.Message.GetExpiry() == 0 || len(refs) == 0 {
			continue
		}
		expiry := min(d.Message.GetExpiry(), s.messageTTLSeconds)
		body, err := proto.Marshal(
			&pb.OutgoingMessage{Body: d.Message.GetBody(), Expiry: expiry, Sender: d.Message.GetSender()},
		)
		if err != nil {
			return nil, nil, fmt.Errorf("кодирование сообщения №%d партии: %w", i+1, err)
		}
		var at []any
		named := map[int]bool{}
		for _, r := range refs {
			name := s.indexKey(tenant, r)
			n, ok := slot[name]
			if !ok {
				keys = append(keys, name)
				n = len(keys)
				slot[name] = n
			}
			if !named[n] {
				named[n] = true
				at = append(at, n)
			}
		}
		args = append(args, i, expiry, body, len(at))
		args = append(args, at...)
	}
	return keys, args, nil
}

// classify считает BSPUSH-PARTIAL безопасным для повтора: счётчик уже
// поглотил mid (commitSource). Ошибку связи можно классифицировать только
// при одной попытке отправки (onceScripter, ADR-0059).
func classify(err error) error {
	var reply goredis.Error
	var op *net.OpError
	var prepare prepareError
	switch {
	case errors.As(err, &reply):
		return err
	case errors.As(err, &op) && op.Op == "dial",
		errors.Is(err, goredis.ErrPoolTimeout), errors.Is(err, goredis.ErrClosed), errors.Is(err, errEvictingPolicy),
		errors.As(err, &prepare):
		return err
	default:
		return fmt.Errorf("%w: %w", push.ErrUncertain, err)
	}
}

// callToken позволяет повторному запуску вернуть прежний результат (ADR-0059).
func callToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("метка вызова партии: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// scriptAnswer читает счётчик строкой: Lua не хранит 16 цифр точно.
func scriptAnswer(raw any) (sec, first int64, err error) {
	pair, ok := raw.([]any)
	if !ok || len(pair) != 2 {
		return 0, 0, fmt.Errorf("скрипт вернул %T вместо пары", raw)
	}
	sec, ok = pair[0].(int64)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул секунду как %T", pair[0])
	}
	digits, ok := pair[1].(string)
	if !ok {
		return 0, 0, fmt.Errorf("скрипт вернул счётчик как %T", pair[1])
	}
	first, err = strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("скрипт вернул счётчик %q: %w", digits, err)
	}
	return sec, first, nil
}
