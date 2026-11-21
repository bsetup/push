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

// Commit выдаёт партии последовательные mid и записывает её сообщения одним
// скриптом (store_commit_script.go, ADR-0040). Тела кодируются здесь, до
// скрипта: тело, которое нельзя закодировать, отказывает партии раньше, чем
// Redis увидит хоть одну команду. Хранимое тело — без mid и created: их
// выдаёт скрипт, а выборка ставит их обратно по mid из ключа тела (Since).
func (s *Store) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	if len(drafts) == 0 {
		return nil, nil
	}
	keys, args, err := s.commitArgs(tenant, drafts)
	if err != nil {
		return nil, err
	}
	// Отметка арендатора для сборщика мусора — своей операцией до скрипта:
	// её ключ в другом слоте, а срок скрипта она не расходует
	// (store_tenants.go).
	s.enlist(ctx, tenant)
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer cancel()

	raw, err := s.commit.Run(ctx, onceScripter{s.client}, keys, args...).Result()
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, classify(err))
	}
	sec, first, err := scriptAnswer(raw)
	if err != nil {
		// Скрипт дошёл до конца, а ответ не разобран: партия записана, но
		// mid её неизвестны.
		return nil, fmt.Errorf("%w: запись партии арендатора %q: %w", push.ErrUncertain, tenant, err)
	}
	ids, err := protocol.IssueRange(sec, first, len(drafts))
	if err != nil {
		// Скрипт отработал, а выданное не собирается в mid: партия записана,
		// но разослать её нечем.
		return nil, fmt.Errorf("%w: выдача mid арендатору %q: %w", push.ErrUncertain, tenant, err)
	}
	return ids, nil
}

// commitArgs собирает KEYS и ARGV скрипта партии. Индексы каналов идут в KEYS
// без повторов, сообщения ссылаются на них номерами; канал, названный
// получателем дважды, второй ссылки не получает — семантика множества, как у
// ZADD оригинала. Сообщения без срока (FR-28) и без получателей в скрипт не
// попадают: mid им выдаёт размер партии, а писать нечего.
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
		// Не protocol.EncodeIssued: mid выдаёт скрипт, и тело хранится без
		// id и created — их ставит Since по ключу тела.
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

// classify отделяет отказ, после которого партия могла остаться
// зафиксированной, от отказа, после которого её нет. Если Redis ответил
// отказом, скрипт до конца не дошёл. BSPUSH-REFUSED не записал ничего.
// BSPUSH-PARTIAL записал начало, но mid партии сгорели вместе со строкой
// счётчика, и повтор безопасен (см. commitSource). Прочие ответы (BUSY,
// LOADING, READONLY) значат, что скрипт не исполнялся. Если соединение не
// установлено, отвергнуто проверкой политики вытеснения (store_check.go) или
// оборвалось на своей подготовке (prepareError, policy.go), команда не
// уходила. Остальное — обрыв или срок после отправки:
// ответ мог потеряться после того, как скрипт отработал (ADR-0040). Судить так
// по одной ошибке можно, потому что попытка одна (onceScripter, ADR-0059).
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

// callToken — метка одного вызова Commit: повторный прогон скрипта того же
// вызова получает по ней ответ первого прогона (ADR-0059,
// store_commit_script.go).
func callToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("метка вызова партии: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// scriptAnswer разбирает ответ скрипта партии: секунду целым и первое значение
// счётчика строкой цифр — числа Lua не держат шестнадцать цифр точно. Форма
// ответа Lua приходит нетипизированной, и молча принять от неё что угодно
// значило бы выдать mid из нулей.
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
