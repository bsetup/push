package redis

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

type fakeConn struct {
	mode   string
	role   string
	hello  error
	policy string
	config error
	asked  int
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
	hello.SetVal(map[string]any{"server": "redis", "mode": c.mode, "role": c.role})
	return nil
}

func (c *fakeConn) ConfigGet(context.Context, string) *goredis.MapStringStringCmd {
	c.asked++
	return goredis.NewMapStringStringResult(map[string]string{"maxmemory-policy": c.policy}, c.config)
}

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

func TestPolicyCheckRefusesConnectionThatBrokeOnHello(t *testing.T) {
	var log answerLog
	check := &policyCheck{react: log.react}

	err := check.check(t.Context(), &fakeConn{hello: io.EOF})

	require.ErrorIsf(t, err, io.EOF, "оборванное на HELLO соединение отвергается")
	assert.Emptyf(t, log.policies, "владельцу отдавать нечего")
}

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

const storeHiddenPolicyRecord = "политика вытеснения Redis не проверена: CONFIG GET недоступен; " +
	"при maxmemory-policy allkeys-* ключ счётчика mid будет вытеснен"

func hiddenPolicyError(reply error) error {
	_, err := evictionPolicy(context.Background(), &fakeConn{config: reply})
	return err
}

// go-redis снимает одну обёртку отказа OnConnect (initPooledConn).
func TestEvictingPolicyRefusalIsDefiniteAndNamesPolicy(t *testing.T) {
	s := &Store{log: newLogBuffer().logger()}
	refusal := s.notePolicy("allkeys-lfu", nil, true)

	require.NotErrorIsf(t, classify(refusal), push.ErrUncertain, "скрипт не уходил: исход определён")
	require.NoErrorf(t, errors.Unwrap(refusal), "отказу снимать нечего: имя политики остаётся")
	require.ErrorIsf(t, refusal, errEvictingPolicy, "отказ узнаётся как отказ политики")
	require.ErrorContainsf(t, refusal, "allkeys-lfu", "отказ называет политику")
}

func TestOnlyTransientConfigGetReplyRefusesConnection(t *testing.T) {
	for reply, hidden := range map[replyError]bool{
		"NOPERM User bspush has no permissions to run the 'config|get' command":                  true,
		"ERR unknown command 'config', with args beginning with: 'get' 'maxmemory-policy'":       true,
		"ERR CONFIG is disabled for this managed instance":                                       true,
		"ERR proxy: command not supported":                                                       true,
		"BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE.": false,
		"LOADING Redis is loading the dataset in memory":                                         false,
		"MASTERDOWN Link with MASTER is down and replica-serve-stale-data is set to 'no'.":       false,
		"TRYAGAIN Multiple keys request during rehashing of slot":                                false,
	} {
		_, err := evictionPolicy(t.Context(), &fakeConn{config: reply})

		require.Errorf(t, err, "ответ %q — не политика", reply)
		assert.Equalf(t, hidden, errors.Is(err, errPolicyHidden), "ответ %q скрывает политику: %v", reply, err)
		logs := newLogBuffer()
		s := &Store{log: logs.logger()}
		check := &policyCheck{react: s.notePolicy}
		cerr := check.check(t.Context(), &fakeConn{config: reply})
		if hidden {
			require.NoErrorf(t, cerr, "скрытая политика соединение не отвергает (%q)", reply)
			assert.Equalf(t, 1, logs.total(), "ответ %q — запись «CONFIG GET недоступен»", reply)
			continue
		}
		require.ErrorIsf(t, cerr, reply, "ответ %q отвергает соединение", reply)
		assert.Zerof(t, logs.total(), "ответ %q — не «CONFIG GET недоступен»: записи нет", reply)
	}
}

func TestConnectionBrokenWhilePreparingIsDefinite(t *testing.T) {
	s := &Store{log: newLogBuffer().logger()}
	check := &policyCheck{react: s.notePolicy}
	for name, cn := range map[string]*fakeConn{
		"обрыв на HELLO":      {hello: io.EOF},
		"обрыв на CONFIG GET": {mode: "standalone", config: io.ErrUnexpectedEOF},
	} {
		err := check.check(t.Context(), cn)
		if unwrapped := errors.Unwrap(err); unwrapped != nil {
			err = unwrapped
		}

		require.Errorf(t, err, "%s: соединение отвергается", name)
		require.NotErrorIsf(t, classify(err), push.ErrUncertain, "%s: скрипт не уходил: исход определён", name)
		assert.Truef(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF),
			"%s: причина обрыва узнаётся: %v", name, err)
	}
}

func TestReplicaWithEvictingPolicyRefusesOnlyItsConnection(t *testing.T) {
	logs := newLogBuffer()
	s, err := NewStore(t.Context(), StoreOptions{
		DSN: "redis://127.0.0.1:1/0", OpTimeout: 200 * time.Millisecond, Logger: logs.logger(),
	})
	require.NoErrorf(t, err, "недоступный Redis хранилищу не отказ")
	t.Cleanup(func() { _ = s.Close() })
	check := &s.policy

	require.NoErrorf(t, check.check(t.Context(), &fakeConn{mode: "cluster", role: "master", policy: "noeviction"}),
		"мастер с noeviction годится")
	for range 2 {
		refusal := check.check(t.Context(), &fakeConn{mode: "cluster", role: "replica", policy: "allkeys-lru"})
		require.Errorf(t, refusal, "соединение с репликой allkeys-* отвергается")
		require.NotErrorIsf(t, classify(refusal), push.ErrUncertain, "скрипт не уходил: исход определён")
		require.ErrorContainsf(t, refusal, "allkeys-lru", "отказ называет политику")
		require.NoErrorf(t, s.refusal(), "реплика хранилищу не отказ")
		require.NoErrorf(t, check.check(t.Context(), &fakeConn{mode: "cluster", role: "master", policy: "noeviction"}),
			"мастер с noeviction годится и после реплики")
	}
	assert.Equalf(t, 1, logs.count(replicaEvictingRecord), "о реплике — одна запись, мастер её не обновляет")
	require.NoErrorf(t, check.check(t.Context(), &fakeConn{mode: "cluster", role: "replica", policy: "noeviction"}),
		"реплика с noeviction годится")

	err = check.check(t.Context(), &fakeConn{mode: "cluster", role: "master", policy: "allkeys-lru"})
	require.ErrorIsf(t, err, errEvictingPolicy, "мастер с allkeys-* — отказ политики")
	assert.Errorf(t, s.refusal(), "отказ мастера запоминается до перезапуска")
}

const replicaEvictingRecord = "реплика Redis хранилища вытесняет любые ключи: соединения с ней отвергаются, " +
	"а после её повышения хранилище откажет"
