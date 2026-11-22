package redis

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// commandLog — команды, которые поддельный сервер получил, по порядку.
type commandLog struct {
	mu   sync.Mutex
	seen [][]string
}

func (l *commandLog) add(args []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, args)
}

// named — команды с именем name (в любом регистре).
func (l *commandLog) named(name string) [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out [][]string
	for _, args := range l.seen {
		if strings.EqualFold(args[0], name) {
			out = append(out, args)
		}
	}
	return out
}

// scriptReply — ответ поддельного сервера на скрипт партии: EVALSHA не знает
// скрипта, EVAL отвечает первой секундой и счётчиком.
func scriptReply(args []string) (string, bool) {
	switch {
	case strings.EqualFold(args[0], "evalsha"):
		return "-NOSCRIPT No matching script. Please use EVAL.\r\n", true
	case strings.EqualFold(args[0], "eval"):
		return "*2\r\n:1700000001\r\n$16\r\n0000000000000001\r\n", true
	}
	return "", false
}

// commitDrafts — партия из одного сообщения со сроком в минуту.
func commitDrafts(t *testing.T) []push.Draft {
	t.Helper()
	ref := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}
	return []push.Draft{{Message: &pb.OutgoingMessage{Body: "тело", Expiry: 60}, Rcpt: []channel.Ref{ref}}}
}

// Партия — один скрипт, и ничего больше на её пути к Redis нет (ADR-0082):
// учёт арендаторов для сборщика мусора — в памяти процесса. Иначе узел,
// зависший на постороннем для партии ключе, съедал бы срок операции, который
// ядро даёт партии целиком, и партия, не отправленная вовсе, получала бы
// неизвестный исход. Сервер отвечает на всё, кроме скрипта, через полторы
// секунды при сроке операции в секунду.
func TestCommitSendsNothingButTheScript(t *testing.T) {
	var log commandLog
	addr := startRESPServer(t, &respServer{own: func(args []string) (string, bool) {
		log.add(args)
		if answer, ok := scriptReply(args); ok {
			return answer, true
		}
		switch strings.ToLower(args[0]) {
		case "hello", "config", "ping", "client":
			return "", false
		}
		time.Sleep(1500 * time.Millisecond)
		return "-ERR unknown command\r\n", true
	}})
	st, err := NewStore(t.Context(), StoreOptions{
		DSN: "redis://" + addr + "/0", OpTimeout: time.Second, Logger: newLogBuffer().logger(),
	})
	require.NoErrorf(t, err, "хранилище собирается")
	t.Cleanup(func() { _ = st.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	ids, err := st.Commit(ctx, "portal", commitDrafts(t))

	require.NoErrorf(t, err, "партия фиксируется в сроке операции")
	assert.Lenf(t, ids, 1, "партия получила mid")
	for _, args := range log.seen {
		name := strings.ToLower(args[0])
		assert.Containsf(t, []string{"hello", "config", "ping", "client", "evalsha", "eval"}, name,
			"на пути партии нет команд, кроме скрипта и подготовки соединения: %q", args)
	}
}

// gcServer — поддельный сервер RESP для сборщика мусора: реестр тел
// арендатора broken испорчен (WRONGTYPE), реестр тел любого другого
// арендатора при первом чтении называет одно протухшее тело, реестры
// индексов пусты; скрипт партии отвечает выдачей. Сервер пишет все команды.
func gcServer(t *testing.T, log *commandLog) string {
	t.Helper()
	var mu sync.Mutex
	listed := map[string]bool{}
	return startRESPServer(t, &respServer{own: func(args []string) (string, bool) {
		log.add(args)
		if answer, ok := scriptReply(args); ok {
			return answer, true
		}
		switch strings.ToLower(args[0]) {
		case "zrange":
			key := args[1]
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(key, "{broken}:gc:msg"):
				return "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n", true
			case strings.HasSuffix(key, ":gc:msg") && !listed[key]:
				listed[key] = true
				body := strings.TrimSuffix(key, "gc:msg") + "msg:1"
				return "*1\r\n$" + strconv.Itoa(len(body)) + "\r\n" + body + "\r\n", true
			}
			return "*0\r\n", true
		case "del":
			return ":" + strconv.Itoa(len(args)-1) + "\r\n", true
		case "zrem":
			return ":" + strconv.Itoa(len(args)-2) + "\r\n", true
		}
		return "", false
	}})
}

// gcStore — хранилище на поддельном сервере с управляемыми часами: сроки
// message_ttl час и channel_ttl два часа, срок реестров — три часа.
func gcStore(t *testing.T, addr string, clock *fixedClock) *Store {
	t.Helper()
	st, err := NewStore(t.Context(), StoreOptions{
		DSN: "redis://" + addr + "/0", OpTimeout: time.Second, Now: clock.Now,
		MessageTTL: time.Hour, ChannelTTL: 2 * time.Hour, Logger: newLogBuffer().logger(),
	})
	require.NoErrorf(t, err, "хранилище собирается")
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// visits — сколько раз сборщик читал реестр тел арендатора.
func visits(log *commandLog, tenant string) int {
	n := 0
	for _, args := range log.named("zrange") {
		if strings.Contains(args[1], "{"+tenant+"}:gc:msg") {
			n++
		}
	}
	return n
}

// Испорченный реестр одного арендатора обход остальных не прерывает (ADR-0082):
// в Redis Cluster слоты арендаторов — на разных мастерах, и отказ одного не
// повод копить историю остальных. Отказ называет арендатора, а тело здорового
// арендатора удалено. Обход идёт по порядку имён: испорченный — первым.
func TestCollectGarbageGoesOnPastBrokenTenant(t *testing.T) {
	var log commandLog
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := gcStore(t, gcServer(t, &log), clock)
	for _, tenant := range []string{"broken", "healthy"} {
		_, err := st.Commit(t.Context(), tenant, commitDrafts(t))
		require.NoErrorf(t, err, "партия арендатора %q фиксируется", tenant)
	}

	removed, err := st.CollectGarbage(t.Context())

	require.Errorf(t, err, "испорченный реестр — отказ сборки мусора")
	assert.Containsf(t, err.Error(), `"broken"`, "отказ называет арендатора: %v", err)
	assert.Equalf(t, 1, removed, "тело здорового арендатора удалено")
	assert.Positivef(t, visits(&log, "healthy"), "здоровый арендатор обойдён после испорченного")
}

// Сборщик обходит арендатора, которому процесс писал, пока записанное может
// быть живо, — срок реестров, три часа от последней партии, — и обходит
// последний раз после его истечения, а затем больше не обходит (ADR-0082).
func TestCollectGarbageVisitsTenantUntilItsHistoryExpires(t *testing.T) {
	var log commandLog
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := gcStore(t, gcServer(t, &log), clock)
	_, err := st.Commit(t.Context(), "portal", commitDrafts(t))
	require.NoErrorf(t, err, "партия фиксируется")

	clock.advance(3*time.Hour - time.Second)
	_, err = st.CollectGarbage(t.Context())
	require.NoError(t, err)
	require.Equalf(t, 1, visits(&log, "portal"), "за секунду до срока реестров арендатор обходится")

	clock.advance(2 * time.Second)
	_, err = st.CollectGarbage(t.Context())
	require.NoError(t, err)
	require.Equalf(t, 2, visits(&log, "portal"), "после срока реестров — последний обход")

	_, err = st.CollectGarbage(t.Context())
	require.NoError(t, err)
	assert.Equalf(t, 2, visits(&log, "portal"), "арендатор с истёкшей историей больше не обходится")
	assert.Emptyf(t, st.writtenTenants(), "список сборщика не растёт арендаторами с истёкшей историей")
}

// Реестры сборщика живут дольше всего, что в них записано: срок — наибольший
// из горизонтов (здесь channel_ttl, два часа) и час запаса на расхождение
// часов Redis и драйвера (ADR-0082). Срок задаёт скрипту партии ARGV[7].
func TestRegistriesOutliveEverythingTheyList(t *testing.T) {
	_, args, err := layoutStore().commitArgs("portal", commitDrafts(t))
	require.NoError(t, err)

	assert.Equalf(t, int64(3*60*60*1000), args[6], "срок реестров в мс — 2 ч горизонта и час запаса")
}

// fixedClock — управляемые часы теста. Читает их и горутина драйвера, поэтому
// доступ под мьютексом: тесты гоняются с -race.
type fixedClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}
