package redis

import (
	"context"
	"errors"
	"io"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// replyError — отказ ответом Redis, как его видит go-redis (goredis.Error).
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

// fakeConn — новое соединение без сервера: ответ HELLO и CONFIG GET.
type fakeConn struct {
	mode   string // режим сервера в ответе HELLO
	hello  error  // отказ HELLO
	policy string
	config error // отказ CONFIG GET
	asked  int   // сколько раз спрошен CONFIG GET
}

func (c *fakeConn) Process(_ context.Context, cmd goredis.Cmder) error {
	if c.hello != nil {
		cmd.SetErr(c.hello)
		return c.hello
	}
	hello, ok := cmd.(*goredis.MapStringInterfaceCmd)
	if !ok {
		panic("проверка политики шлёт через Process только HELLO")
	}
	hello.SetVal(map[string]any{"server": "redis", "mode": c.mode})
	return nil
}

func (c *fakeConn) ConfigGet(context.Context, string) *goredis.MapStringStringCmd {
	c.asked++
	return goredis.NewMapStringStringResult(map[string]string{"maxmemory-policy": c.policy}, c.config)
}

// answerLog — ответы, отданные владельцу проверки политики.
type answerLog struct {
	policies []string
	fresh    []bool
}

func (l *answerLog) react(policy string, err error, fresh bool) error {
	if err != nil {
		policy = "отказ"
	}
	l.policies = append(l.policies, policy)
	l.fresh = append(l.fresh, fresh)
	return nil
}

// Политика спрашивается на каждом новом соединении (ADR-0081), и владелец
// узнаёт каждый ответ, а новым считается только ответ, отличный от прошлого:
// иначе пул в десятки соединений писал бы в журнал десятки одинаковых
// записей, а смену политики после переключения мастера — ни одной. Отказ
// связи — не ответ: он новым не бывает и не стирает прошлого. Соединение
// Sentinel не спрашивается вовсе, а отказ HELLO ответом Redis — узел с
// данными старше 6.2.
func TestPolicyIsAskedOnEveryConnectionAndNewAnswersAreMarked(t *testing.T) {
	var log answerLog
	check := &policyCheck{react: log.react}
	hidden := replyError("NOPERM User bspush has no permissions to run the 'config|get' command")
	for _, cn := range []*fakeConn{
		{mode: "standalone", policy: "noeviction"},
		{mode: "standalone", policy: "noeviction"},
		{mode: "sentinel", policy: "noeviction"},
		{mode: "standalone", policy: "allkeys-lru"},
		{mode: "standalone", config: io.EOF},
		{mode: "standalone", policy: "allkeys-lru"},
		{mode: "standalone", config: hidden},
		{mode: "standalone", config: hidden},
		{hello: replyError("ERR unknown command 'hello'"), policy: "noeviction"},
	} {
		require.NoErrorf(t, check.check(t.Context(), cn), "соединение %+v не отвергается", cn)
		if cn.mode == "sentinel" {
			assert.Zerof(t, cn.asked, "у Sentinel политику не спрашивают")
		}
	}

	assert.Equalf(t, []string{"noeviction", "noeviction", "allkeys-lru", "отказ", "allkeys-lru", "отказ", "отказ",
		"noeviction"}, log.policies, "владелец узнаёт ответ каждого соединения с данными")
	assert.Equalf(t, []bool{true, false, true, false, false, true, false, true}, log.fresh,
		"новый — только ответ, отличный от прошлого")
}

// Отказ HELLO связью — отказ соединению: о его сервере ничего не известно.
func TestPolicyCheckRefusesConnectionThatBrokeOnHello(t *testing.T) {
	var log answerLog
	check := &policyCheck{react: log.react}

	err := check.check(t.Context(), &fakeConn{hello: io.EOF})

	require.ErrorIsf(t, err, io.EOF, "оборванное на HELLO соединение отвергается")
	assert.Emptyf(t, log.policies, "владельцу отдавать нечего")
}

// Хранилище отвергает соединение с Redis, вытесняющим любые ключи, и
// запоминает отказ до перезапуска (ADR-0035, ADR-0081): мастер с годной
// политикой после ещё одного переключения отказа не снимает — счётчик mid мог
// уйти, пока хранилище работало бы. Непрочитанная политика — предупреждение
// о новом ответе, отказ связи — отказ соединению без отказа хранилищу.
func TestStoreRefusesEvictingPolicyUntilRestart(t *testing.T) {
	logs := newLogBuffer()
	s := &Store{log: logs.logger()}
	hidden := replyError("NOPERM User bspush has no permissions to run the 'config|get' command")

	require.NoErrorf(t, s.notePolicy("noeviction", nil, true), "noeviction годится")
	require.NoErrorf(t, s.notePolicy("", errPolicyHidden, true), "непрочитанная политика — не отказ")
	assert.Equalf(t, 1, logs.count(storeHiddenPolicyRecord), "о непрочитанной политике — предупреждение")
	require.NoErrorf(t, s.notePolicy("", hiddenPolicyError(hidden), false), "повтор ответа — не отказ")
	assert.Equalf(t, 1, logs.count(storeHiddenPolicyRecord), "о повторе ответа запись не пишется")
	require.ErrorIsf(t, s.notePolicy("", io.EOF, false), io.EOF, "отказ связи отвергает соединение")
	_, cancel, err := s.begin(t.Context())
	require.NoErrorf(t, err, "отказ связи хранилищу не отказ")
	cancel()

	refusal := s.notePolicy("allkeys-lru", nil, true)
	require.ErrorIsf(t, refusal, errEvictingPolicy, "allkeys-* отвергает соединение")
	require.ErrorContainsf(t, refusal, "allkeys-lru", "отказ называет политику")
	require.NoErrorf(t, s.notePolicy("noeviction", nil, true), "годный мастер после переключения соединение берёт")
	_, _, err = s.begin(t.Context())
	assert.Equalf(t, refusal, err, "отказ политики запоминается до перезапуска: %v", err)
}

// storeHiddenPolicyRecord — начало записи хранилища о непрочитанной политике.
const storeHiddenPolicyRecord = "политика вытеснения Redis не проверена: CONFIG GET недоступен; " +
	"при maxmemory-policy allkeys-* ключ счётчика mid будет вытеснен"

// hiddenPolicyError — отказ CONFIG GET так, как его отдаёт evictionPolicy.
func hiddenPolicyError(reply error) error {
	_, err := evictionPolicy(context.Background(), &fakeConn{config: reply})
	return err
}

// Отказ политики на новом соединении партия получает раньше отправки
// скрипта: он определённый, а не неизвестный исход (ADR-0059), и ядро
// партию не теряет без попытки. Имя политики отказ несёт и после того, как
// go-redis снимет с отказа OnConnect одну обёртку (initPooledConn).
func TestEvictingPolicyRefusalIsDefiniteAndNamesPolicy(t *testing.T) {
	s := &Store{log: newLogBuffer().logger()}
	refusal := s.notePolicy("allkeys-lfu", nil, true)

	require.NotErrorIsf(t, classify(refusal), push.ErrUncertain, "скрипт не уходил: исход определён")
	require.NoErrorf(t, errors.Unwrap(refusal), "отказу снимать нечего: имя политики остаётся")
	require.ErrorIsf(t, refusal, errEvictingPolicy, "отказ узнаётся как отказ политики")
	require.ErrorContainsf(t, refusal, "allkeys-lfu", "отказ называет политику")
}
