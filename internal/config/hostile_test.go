package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostileCase — ожидание по одной враждебной конфигурации
// (testdata/hostile/, заголовок каждого файла называет дефект). Отказ
// проверяется подстроками текста, а не одним фактом ошибки: «упало где-то» —
// не то же самое, что «отказано с объяснением».
type hostileCase struct {
	// env — переменные окружения прогона парами имя, значение.
	env []string
	// refuse — подстроки, обязанные быть в тексте отказа; пусто — файл
	// обязан приниматься.
	refuse []string
	// warn — подстроки предупреждений принятого файла: каждая обязана
	// найтись, и каждое предупреждение обязано содержать одну из них.
	warn []string
	// check — дополнительное утверждение о принятой конфигурации.
	check func(t *testing.T, cfg Config)
}

// Каждый файл testdata/hostile/ — с ожидаемым отказом или
// предупреждением. Файл без строки таблицы — тоже отказ теста: новая
// враждебная конфигурация без ожидания ничего не доказывает.
func TestHostileConfigurations(t *testing.T) {
	// Ключи враждебных конфигураций короткие: ключи в файлах testdata не
	// удлиняются — файлы свидетельствуют о находках, — а короткий ключ портала
	// — предупреждение (ADR-0060).
	shortKey := []string{"security.key короче 32 байт"}
	cases := map[string]hostileCase{
		// Контроли: на них разбор вёл себя верно и до исправлений.
		"algo.toml":           {refuse: []string{`security.algo = "SHA1"`}},
		"bad.toml":            {refuse: []string{"разбор TOML"}},
		"bad2.toml":           {refuse: []string{"разбор TOML"}},
		"base.toml":           {warn: shortKey},
		"cidr.toml":           {refuse: []string{"security.trusted_proxies", `"10.0.0.1"`}},
		"clusterstoreok.toml": {refuse: []string{"bus.dsn"}},
		"emptylist.toml":      {refuse: []string{"пустой routes"}},
		"nokey.toml":          {refuse: []string{"NFR-18"}},
		"obsdup.toml":         {refuse: []string{`observability.address = "127.0.0.1:19090"`}},
		"obswild.toml":        {refuse: []string{"разбор TOML"}},
		"pp.toml":             {warn: shortKey},
		"pprof.toml":          {warn: shortKey},
		"ratewarn.toml":       {warn: shortKey},
		"tenantsql.toml":      {warn: shortKey},
		"typo1.toml":          {refuse: []string{"неизвестные ключи", "listner"}},
		"typo2.toml":          {refuse: []string{"неизвестные ключи", "max_paylod"}},
		"leak.toml": {warn: shortKey, check: func(t *testing.T, cfg Config) {
			for _, s := range cfg.ResolvedSources() {
				assert.NotContainsf(t, s.DSN, "SECRETPW4", "пароль строки подключения в выводе config: %+v", s)
			}
		}},
		"r.toml": {
			warn: []string{"security.key не действует", `ключ арендатора "a" короче 32 байт`},
			check: func(t *testing.T, cfg Config) {
				for _, s := range cfg.ResolvedSources() {
					assert.NotContainsf(t, s.DSN, "TENANTSECRET", "ключ арендатора в выводе config: %+v", s)
					assert.NotContainsf(t, s.DSN, "SIGNKEY123", "ключ подписи в выводе config: %+v", s)
				}
				assert.Equalf(t, Redacted, cfg.ResolvedSources()[0].DSN,
					"путь с «@» скрывается целиком: граница пароля в нём неизвестна")
			},
		},
		// inspect на базе, которой нет, — свойство подкоманды, а не разбора:
		// его проверяет cmd/bsetup-pushd; конфигурация сама по себе корректна.
		"ins.toml":  {warn: shortKey},
		"ins2.toml": {warn: shortKey},

		// Дефекты разбора, найденные враждебными конфигурациями.
		"alldisabled.toml": {refuse: []string{"ни одного включённого арендатора"}},
		"badaddr.toml":     {refuse: []string{`listener[0].address = "notanaddr"`, "host:port"}},
		"dupl.toml":        {refuse: []string{`"localhost:18081"`, `"127.0.0.1:18081"`, "конфликт биндинга"}},
		"duproute.toml":    {refuse: []string{`listener[1]: маршрут "sub" повторён`}},
		"envl.toml": {
			env:  []string{"BSPUSH_LISTENER_0_ADDRESS", "127.0.0.1:18092"},
			warn: shortKey,
			check: func(t *testing.T, cfg Config) {
				require.NotEmptyf(t, cfg.Listeners, "слушатели по умолчанию обязаны подставиться")
				assert.Equalf(t, "127.0.0.1:18092", cfg.Listeners[0].Address,
					"BSPUSH_LISTENER_0_ADDRESS обязан действовать и без [[listener]] в файле")
			},
		},
		"hostcase.toml": {refuse: []string{`"a.example.com"`, `"A.example.com"`, "без учёта регистра"}},
		"neg1.toml":     {refuse: []string{"limits.max_payload = -5", "limits.max_messages_per_request = -1"}},
		"neg2.toml":     {refuse: []string{"limits.max_payload = -5"}},
		"obsempty.toml": {refuse: []string{`observability.address = "bad"`, "host:port"}},
		"obsw.toml": {refuse: []string{`"0.0.0.0:19091"`, `observability.address = "127.0.0.1:19091"`,
			"конфликт биндинга"}},
		"pathdup.toml": {refuse: []string{"paths.sub и paths.subws", "paths.sub и paths.pub", "paths.subws и paths.pub"}},
		"portbig.toml": {refuse: []string{`listener[0].address = "127.0.0.1:99999"`, "порт"}},
		"reload0.toml": {refuse: []string{"tenants.reload_interval = 0s"}},
		"shut.toml": {refuse: []string{"server.shutdown_timeout = -1s", "server.read_header_timeout = 0s",
			"server.max_header_bytes = -1"}},
		"suffix.toml": {refuse: []string{"server.instance_suffix"}},
		"tendefault.toml": {
			warn: []string{"security.key не действует", `ключ арендатора "default" короче 32 байт`},
			check: func(t *testing.T, cfg Config) {
				require.Lenf(t, cfg.TenantList, 1, "явный арендатор default — обычный арендатор")
				assert.Equalf(t, "default", cfg.TenantList[0].ID, "id явного арендатора")
			},
		},
		"tenwskey.toml": {refuse: []string{`tenant[0] (id = "a"): key`, "пробел"}},
		"tl.toml": {
			env:  []string{"BSPUSH_LIMITS_MAX_PAYLOAD", "2048", "BSPUSH_LIMITS_MESSAGE_TTL", "1h"},
			warn: []string{`ключ арендатора "a" короче 32 байт`},
			check: func(t *testing.T, cfg Config) {
				require.Lenf(t, cfg.TenantList, 1, "арендатор из файла")
				assert.Equalf(t, 2048, cfg.TenantList[0].Limits.MaxPayload,
					"BSPUSH_LIMITS_MAX_PAYLOAD обязан доходить до арендатора без своего лимита")
				assert.Equalf(t, time.Hour, cfg.TenantList[0].Limits.MessageTTL.Duration(),
					"BSPUSH_LIMITS_MESSAGE_TTL обязан доходить до арендатора без своего лимита")
			},
		},
		"tls.toml":  {refuse: []string{"listener[1].tls", "/nonexist.pem"}},
		"ttl0.toml": {refuse: []string{"limits.online_ttl = 0s", "limits.message_ttl = 0s", "limits.channel_ttl = -5s"}},
		"ws.toml":   {refuse: []string{"security.key", "пробел"}},
		"zero.toml": {refuse: []string{"limits.max_payload = 0", "limits.max_messages_per_request = 0",
			"limits.max_conn_per_channel = 0"}},

		// Диагностический ключ и поарендный срок истории.
		"testkeyws.toml": {refuse: []string{"security.test_key", "пробел"}},
		"testkeyph.toml": {refuse: []string{"security.test_key", "плейсхолдер"}},
		"tenantttl.toml": {refuse: []string{"tenant[0].limits.message_ttl", "только понизить"}},

		// Строка PostgreSQL с «@» в пароле.
		"pgat.toml": {refuse: []string{"store.dsn", "не разобрана"}},
	}

	files, err := filepath.Glob(filepath.Join("testdata", "hostile", "*.toml"))
	require.NoErrorf(t, err, "список враждебных конфигураций")
	var names []string
	for _, f := range files {
		names = append(names, filepath.Base(f))
	}
	for name := range cases {
		assert.Containsf(t, names, name, "у строки таблицы %s нет файла в testdata/hostile/", name)
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			c, ok := cases[name]
			require.Truef(t, ok, "у враждебной конфигурации %s нет ожидания в таблице", name)
			src, err := os.ReadFile(filepath.Join("testdata", "hostile", name))
			require.NoErrorf(t, err, "чтение %s", name)

			cfg, warnings, err := Parse(src, env(c.env...))

			if len(c.refuse) > 0 {
				require.Errorf(t, err, "%s обязан отвергаться", name)
				for _, want := range c.refuse {
					assert.Containsf(t, err.Error(), want, "отказ %s обязан называть %q:\n%v", name, want, err)
				}
				return
			}
			require.NoErrorf(t, err, "%s обязан приниматься", name)
			for _, want := range c.warn {
				assert.Truef(t, slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) }),
					"%s: ожидалось предупреждение %q, получено: %q", name, want, warnings)
			}
			for _, w := range warnings {
				assert.Truef(t, slices.ContainsFunc(c.warn, func(want string) bool { return strings.Contains(w, want) }),
					"%s: неожиданное предупреждение %q", name, w)
			}
			if c.check != nil {
				c.check(t, cfg)
			}
		})
	}
}
