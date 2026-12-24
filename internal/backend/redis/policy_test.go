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

// replyError — отказ ответом Redis, как его видит go-redis (goredis.Error).
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

// fakeConn — новое соединение без сервера: ответ HELLO и CONFIG GET.
type fakeConn struct {
	mode   string // режим сервера в ответе HELLO
	role   string // роль сервера в ответе HELLO: master или replica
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
	hello.SetVal(map[string]any{"server": "redis", "mode": c.mode, "role": c.role})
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

// Отказ соединения — только на преходящем ответе CONFIG GET: BUSY (у CONFIG
// GET нет флага allow-busy, по документации Redis), LOADING, MASTERDOWN,
// TRYAGAIN — тот же сервер скоро ответит политикой, и хранилище не пишет в
// журнал неверное «CONFIG GET недоступен». Любой другой ответ — политика
// скрыта: NOPERM, переименованная команда, незнакомый текст управляемого
// Redis или прокси. Такой ответ сам не изменится, и хранилище, отвергающее
// соединение на нём, не работало бы вовсе, хотя политику проверить остаётся
// эксплуатанту (site/content/docs/deployment/redis.md).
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

// Обрыв связи на подготовке соединения (HELLO, CONFIG GET) — определённый
// отказ: команда, ради которой открывалось соединение, ещё не уходила
// (ADR-0059). go-redis снимает с отказа OnConnect одну обёртку
// (initPooledConn, v9.23.0) — тест делает то же, — и причина обрыва
// остаётся узнаваемой.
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

// В Redis Cluster клиент держит соединения и с репликами: через них он
// читает раскладку слотов (ADR-0082). Запись идёт только на мастер, и
// allkeys-* у реплики — не отказ хранилища: хранилище работает, а соединение
// с такой репликой отвергается — после её повышения оно возило бы запись на
// мастер, политику которого никто не проверил. Отказ этому соединению
// определённый: скрипт не уходил. Мастер с allkeys-* — прежний отказ до
// перезапуска. Ответы реплик и мастеров новыми считаются порознь: пул
// кластера открывает и те и другие вперемешку.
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

// replicaEvictingRecord — начало записи хранилища о реплике allkeys-*.
const replicaEvictingRecord = "реплика Redis хранилища вытесняет любые ключи: соединения с ней отвергаются, " +
	"а после её повышения хранилище откажет"
