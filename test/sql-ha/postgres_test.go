//go:build backends

package sqlha

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPostgresHAFailover — сквозная проверка отказоустойчивости SQL на стенде
// primary/standby: выбор writer обеими формами многоадресной строки
// подключения (standby первым, target_session_attrs=read-write), молчащий
// первый адрес, а затем разрушающее переключение — фенсинг primary,
// promotion standby и восстановление прежних SQL-пулов и живого процесса без
// их пересоздания (NFR-39).
func TestPostgresHAFailover(t *testing.T) {
	st := requireStand(t)
	primaryEP := endpointOf(st.primary)
	standbyEP := endpointOf(st.standby)

	// Стенд обязан быть репликой, а не двумя независимыми серверами: иначе
	// выбор writer ничего не доказывал бы.
	require.Equalf(t, "false", queryScalar(t, st.primary.String(), "SELECT pg_is_in_recovery()"),
		"экспортированный primary обязан быть вне recovery")
	require.Equalf(t, "true", queryScalar(t, st.standby.String(), "SELECT pg_is_in_recovery()"),
		"экспортированный standby обязан быть в recovery")

	require.NotNilf(t, st.primary.User, "адрес primary обязан нести учётные данные стенда")
	user := st.primary.User.Username()
	password, hasPassword := st.primary.User.Password()
	require.Truef(t, hasPassword, "адрес primary обязан нести пароль стенда")
	database := strings.TrimPrefix(st.primary.Path, "/")
	require.NotEmptyf(t, database, "адрес primary обязан называть базу стенда")

	forms := []struct {
		name          string
		build         func(searchPath string, eps ...endpoint) string
		tenant        string
		channel       string
		silentChannel string
		body          string
	}{
		{
			name: "URL",
			build: func(searchPath string, eps ...endpoint) string {
				return multiHostURL(user, password, database, searchPath, eps...)
			},
			tenant:        "portal-ha-url",
			channel:       "aa000000000000000000000000000031",
			silentChannel: "aa000000000000000000000000000033",
			body:          "выбор writer: URL",
		},
		{
			name: "ключ=значение",
			build: func(searchPath string, eps ...endpoint) string {
				return multiHostKeyValue(user, password, database, searchPath, eps...)
			},
			tenant:        "portal-ha-kv",
			channel:       "aa000000000000000000000000000032",
			silentChannel: "aa000000000000000000000000000034",
			body:          "выбор writer: ключ=значение",
		},
	}

	// Standby идёт первым: соединение на него не годится для записи, и pgx
	// обязан взять следующий адрес по target_session_attrs=read-write.
	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			schema := spaceName()
			freshSchema(t, st.primary.String(), schema)
			exerciseSQL(t, form.build(schema, standbyEP, primaryEP),
				form.tenant, "ha-"+schema, "k-"+schema, form.body, mustChannel(t, form.channel))
		})
	}

	// Молчащий первый адрес — не то же самое, что занятый порт: TCP-сессия
	// устанавливается, и без connect_timeout=1 чёрный адрес израсходовал бы
	// весь срок операции до второго. Это проверяется обеими формами DSN.
	t.Run("молчащий первый адрес", func(t *testing.T) {
		silent := startSilent(t)
		for _, form := range forms {
			t.Run(form.name, func(t *testing.T) {
				before := silent.accepted.Load()
				schema := spaceName()
				freshSchema(t, st.primary.String(), schema)
				exerciseSQL(t, form.build(schema, silent.endpoint(), primaryEP),
					form.tenant+"-silent", "ha-silent-"+schema, "k-"+schema,
					form.body+" (молчащий первый адрес)", mustChannel(t, form.silentChannel))
				require.Greaterf(t, silent.accepted.Load(), before,
					"молчащий первый адрес обязан принять соединение пробы")
			})
		}
	})

	// Разрушающая часть: фенсинг primary, promotion standby и восстановление
	// прежних SQL-пулов и живого процесса без их пересоздания (NFR-39).
	exerciseFailover(t, st)
}
