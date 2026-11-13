package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Валидатор отклоняет заведомо неработоспособные сочетания (docs/configuration.md
// §7). Каждый случай — конфигурация, которая синтаксически верна, но работать
// не может; сообщение обязано называть причину, иначе оператору нечего чинить.
func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // подстрока, обязанная быть в сообщении
	}{
		{
			name: "cluster со sqlite в Store",
			src:  "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n[store]\ndriver=\"sqlite\"\ndsn=\"/tmp/s.db\"\n[bus]\ndsn=\"redis://h/0\"\n[presence]\ndsn=\"redis://h/0\"\n",
			want: "store",
		},
		{
			name: "cluster с локальной шиной",
			src:  "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n[store]\ndsn=\"redis://h/0\"\n[bus]\ndriver=\"local\"\n[presence]\ndsn=\"redis://h/0\"\n",
			want: "bus",
		},
		{
			name: "cluster с presence в памяти",
			src:  "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n[store]\ndsn=\"redis://h/0\"\n[bus]\ndsn=\"redis://h/0\"\n[presence]\ndriver=\"memory\"\n",
			want: "presence",
		},
		{
			name: "пустой путь маршрута",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[paths]\npub=\"\"\n",
			// Не просто «paths.pub»: пустая строка попадает и под правило о
			// ведущем слэше, и такой ассершн прошёл бы без проверки пустоты.
			want: "перехватил бы весь слушатель",
		},
		{
			name: "путь маршрута без ведущего слэша",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[paths]\nrest=\"bitrix/rest/\"\n",
			want: "paths.rest",
		},
		{
			name: "нет ни ключа подписи, ни арендаторов",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n",
			want: "security.key",
		},
		{
			name: "арендатор без ключа",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"\"\n",
			want: "key",
		},
		{
			name: "два арендатора с одинаковым id",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k1\"\n[[tenant]]\nid=\"a\"\nkey=\"k2\"\n",
			want: "id",
		},
		{
			name: "два арендатора с общим хостом",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k1\"\nhosts=[\"x.ru\"]\n[[tenant]]\nid=\"b\"\nkey=\"k2\"\nhosts=[\"x.ru\"]\n",
			want: "x.ru",
		},
		{
			name: "два арендатора с одинаковым client_id",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k1\"\nclient_id=\"c\"\n[[tenant]]\nid=\"b\"\nkey=\"k2\"\nclient_id=\"c\"\n",
			want: "client_id",
		},
		{
			name: "источник арендаторов sql без dsn",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[tenants]\nsource=\"sql\"\n",
			want: "tenants.dsn",
		},
		{
			name: "драйвер требует dsn, а его нет",
			src:  "[security]\nkey=\"k\"\n[store]\ndriver=\"sqlite\"\n",
			want: "dsn",
		},
		{
			name: "слушатель без маршрутов",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[]\n",
			want: "routes",
		},
		{
			name: "неизвестный маршрут у слушателя",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"subs\"]\n",
			want: "subs",
		},
		{
			// Маршрута /server-stat/ нет (ADR-0064): конфигурация, где он
			// остался, отвергается при старте, а не теряет его молча.
			name: "снятый маршрут stat у слушателя",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"pub\",\"stat\"]\n",
			want: `маршрут "stat" не поддерживается`,
		},
		{
			name: "снятый ключ stat в [paths]",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[paths]\nstat=\"/server-stat/\"\n",
			want: "неизвестные ключи в конфигурации: paths",
		},
		{
			name: "два слушателя на одном адресе",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"sub\"]\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"pub\"]\n",
			want: "127.0.0.1:1",
		},
		{
			name: "TLS задан наполовину",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"sub\"]\n[listener.tls]\ncert_file=\"/c.pem\"\n",
			want: "key_file",
		},
		{
			name: "адрес метрик совпадает с адресом слушателя",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:9090\"\nroutes=[\"sub\"]\n",
			want: "observability.address",
		},
		{
			name: "неизвестный режим",
			src:  "[server]\nmode=\"turbo\"\n[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n",
			want: "turbo",
		},
		{
			name: "неизвестный драйвер Store",
			src:  "[security]\nkey=\"k\"\n[store]\ndriver=\"mongo\"\ndsn=\"x\"\n",
			want: "mongo",
		},
		{
			name: "неизвестный алгоритм подписи",
			src:  "[security]\nkey=\"k\"\nalgo=\"md5\"\n[store]\ndsn=\"/tmp/s.db\"\n",
			want: "md5",
		},
		{
			name: "неизвестный формат лога",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[log]\nformat=\"xml\"\n",
			want: "xml",
		},
		{
			name: "битый CIDR в доверенных сетях",
			src:  "[security]\nkey=\"k\"\ntrusted_proxies=[\"10.0.0.1\"]\n[store]\ndsn=\"/tmp/s.db\"\n",
			want: "10.0.0.1",
		},
		{
			name: "кластер с присутствием в файле SQLite",
			src: "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n[store]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n" +
				"[bus]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n[presence]\ndriver=\"sql\"\ndsn=\"/var/lib/bsetup-pushd/presence.db\"\n",
			want: "presence.dsn",
		},
		{
			// Потолок — 16 МиБ: тело выше него не принимает ни одно хранилище
			// при настройках по умолчанию (П5-13).
			name: "max_payload выше 16 МиБ",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[limits]\nmax_payload=16777217\n",
			want: "limits.max_payload",
		},
		{
			name: "max_payload арендатора выше 16 МиБ",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k\"\n[tenant.limits]\nmax_payload=33554432\n",
			want: "tenant[0].limits.max_payload",
		},
		{
			// Потолок — 1000: CHANNEL_ID подписки такой длины ещё помещается
			// одним запросом отметки присутствия у SQL-драйверов (П3-12,
			// ADR-0037).
			name: "max_channels_per_request выше 1000",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[limits]\nmax_channels_per_request=1001\n",
			want: "limits.max_channels_per_request = 1001",
		},
		{
			name: "max_channels_per_request арендатора выше 1000",
			src:  "[store]\ndsn=\"/tmp/s.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k\"\n[tenant.limits]\nmax_channels_per_request=65536\n",
			want: "tenant[0].limits.max_channels_per_request",
		},
		{
			name: "битый CIDR в списке доступа к pprof",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[observability]\npprof_allow=[\"localhost\"]\n",
			want: "localhost",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.Errorf(t, err, "конфигурация обязана быть отклонена: %s", c.name)
			assert.Containsf(t, err.Error(), c.want,
				"сообщение обязано называть причину %q, получено: %v", c.want, err)
		})
	}
}

// Нулевые и отрицательные лимиты и длительности — не «без предела», а ошибка
// конфигурации: на коде до шага 22 валидатор их пропускает, и max_payload = 0
// молча выключает предел размера тела, а нулевой message_ttl делает каждое
// сообщение эфемерным (П8-02, П11-09).
func TestNonPositiveLimitsAreRejected(t *testing.T) {
	cases := map[string]string{
		"max_payload = 0":               "max_payload = 0",
		"max_messages_per_request = -5": "max_messages_per_request = -5",
		"max_channels_per_request = 0":  "max_channels_per_request = 0",
		"message_ttl = 0s":              "message_ttl = \"0s\"",
		"max_conn_per_channel = -1":     "max_conn_per_channel = -1",
	}

	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[security]\nkey = \"k\"\n[limits]\n" + line + "\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "лимит %s обязан отвергаться валидатором", name)
		})
	}
}

// Сам потолок допустим: граница — «не больше 16 МиБ», а не «меньше», и
// конфигурация с ровно 16 МиБ обязана стартовать (П5-13).
func TestMaxPayloadAtCeilingIsAccepted(t *testing.T) {
	// Буфер писателя не меньше предела тела (ADR-0043): поднятый предел тела
	// поднимает и его.
	src := "[server]\nmax_buffer_bytes=16777216\n" +
		"[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[limits]\nmax_payload=16777216\n" +
		"[[tenant]]\nid=\"a\"\nkey=\"k\"\n[tenant.limits]\nmax_payload=16777216\n"

	cfg, _, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "max_payload ровно 16 МиБ обязан приниматься")
	assert.Equalf(t, 16777216, cfg.Limits.MaxPayload, "limits.max_payload")
}

// Потолок числа каналов в списке тоже включительный: ровно 1000 — рабочая
// конфигурация и для общей секции, и для арендатора (П3-12, ADR-0037).
func TestMaxChannelsPerRequestAtCeilingIsAccepted(t *testing.T) {
	src := "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[limits]\nmax_channels_per_request=1000\n" +
		"[[tenant]]\nid=\"a\"\nkey=\"k\"\n[tenant.limits]\nmax_channels_per_request=1000\n"

	cfg, _, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "max_channels_per_request ровно 1000 обязан приниматься")
	assert.Equalf(t, 1000, cfg.Limits.MaxChannelsPerRequest, "limits.max_channels_per_request")
	assert.Equalf(t, MaxChannelsPerListCeiling, cfg.Limits.MaxChannelsPerRequest,
		"потолок валидатора и есть то значение, которое драйверы присутствия обязаны принимать")
}

// Нулевой порт означает «любой свободный», и два таких адреса не конфликтуют
// никогда: их выдаёт ядро, и выдаёт разными. Отказ на совпадении записи
// запрещал бы совершенно рабочую конфигурацию — ту, на которой поднимаются
// тесты и одноразовые запуски.
func TestValidateAllowsRepeatedEphemeralPort(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "два слушателя на нулевом порту",
			src: "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n" +
				"[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"sub\"]\n" +
				"[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"pub\"]\n",
		},
		{
			name: "служебный слушатель на нулевом порту рядом со слушателем",
			src: "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n" +
				"[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"sub\"]\n" +
				"[observability]\naddress=\"127.0.0.1:0\"\n",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.NoErrorf(t, err, "нулевой порт конфликтом биндинга не является: %v", err)
		})
	}
}

// Кластер с присутствием в сетевой СУБД — рабочая конфигурация, и отличать её
// от файла обязан тот же признак, что отвергает файл. Без этого случая проверка
// «это файл» могла бы считать файлом любую строку подключения и запрещать
// всё подряд.
func TestValidateAllowsClusterPresenceOnNetworkDatabase(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
	}{
		{name: "postgres по URL", dsn: "postgres://user:pass@db:5432/bspush"},
		{name: "mysql в форме драйвера", dsn: "user:pass@tcp(db:3306)/bspush"},
		{name: "mysql по URL", dsn: "mysql://user:pass@db:3306/bspush"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := "[server]\nmode=\"cluster\"\n[security]\nkey=\"k\"\n" +
				"[store]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n[bus]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n" +
				"[presence]\ndriver=\"sql\"\ndsn=\"" + c.dsn + "\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "сетевая СУБД в присутствии кластера обязана приниматься: %v", err)
		})
	}
}

// Подозрительные, но работоспособные сочетания не блокируют старт — они должны
// быть видны оператору через config, а не превращаться в отказ.
func TestValidateWarns(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "sqlite при внешней шине",
			src:  "[server]\nmode=\"single\"\n[security]\nkey=\"k\"\n[store]\ndriver=\"sqlite\"\ndsn=\"/tmp/s.db\"\n[bus]\ndsn=\"redis://h/0\"\n[presence]\ndsn=\"redis://h/0\"\n",
			want: "локальной",
		},
		{
			name: "single с памятью в Store",
			src:  "[server]\nmode=\"single\"\n[security]\nkey=\"k\"\n[store]\ndriver=\"memory\"\n[bus]\ndsn=\"redis://h/0\"\n[presence]\ndsn=\"redis://h/0\"\n",
			want: "перезапуск",
		},
		{
			name: "single с presence в памяти",
			src:  "[server]\nmode=\"single\"\n[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndsn=\"redis://h/0\"\n[presence]\ndriver=\"memory\"\n",
			want: "presence",
		},
		{
			name: "пороги частоты заданы при выключенном ограничении",
			src:  "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[limits]\nrate_limit_pub_rps=10\n",
			want: "rate_limit_enabled",
		},
		{
			name: "диагностический ключ совпадает с боевым",
			src:  "[security]\nkey=\"" + key32 + "\"\ntest_key=\"" + key32 + "\"\n[store]\ndsn=\"/tmp/s.db\"\n",
			want: "security.test_key совпадает с security.key",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, warnings, err := Parse([]byte(c.src), noEnv)

			require.NoErrorf(t, err, "предупреждение не должно блокировать старт: %v", err)
			assert.Truef(t, containsSubstring(warnings, c.want),
				"ожидалось предупреждение со словом %q, получено: %v", c.want, warnings)
		})
	}
}

// key32 — ключ ровно в 32 байта: нижняя граница длины ключа подписи (ADR-0060).
const key32 = "0123456789abcdef0123456789abcdef"

// Диагностический ключ подписывает каналы любого арендатора (ADR-0028), а
// задаёт его сам эксплуатант: короче 32 байт — отказ при старте, граница
// включительно (ADR-0060, СК-24). Длина — в байтах: ключ берётся как есть, и
// кириллица весит вдвое. Раньше принимался ключ любой длины, хоть «test».
func TestShortTestKeyIsRejected(t *testing.T) {
	cases := []struct {
		name, testKey string
		refuse        bool
	}{
		{"два символа", "ZZ", true},
		{"31 байт", key32[:31], true},
		{"32 байта", key32, false},
		{"33 байта", key32 + "!", false},
		{"16 кириллических букв — 32 байта", strings.Repeat("ключ", 4), false},
		{"15 кириллических букв — 30 байт", strings.Repeat("ключ", 4)[:30], true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := "[security]\nkey=\"" + key32 + "-основной\"\ntest_key=\"" + c.testKey + "\"\n[store]\ndsn=\"/tmp/s.db\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			if !c.refuse {
				assert.NoErrorf(t, err, "test_key в %d байт принимается", len(c.testKey))
				return
			}
			require.Errorf(t, err, "test_key в %d байт обязан отвергаться", len(c.testKey))
			assert.Containsf(t, err.Error(), "security.test_key короче 32 байт", "отказ называет ключ и предел: %v", err)
			assert.NotContainsf(t, err.Error(), c.testKey, "отказ не цитирует ключ: %v", err)
		})
	}

	_, _, err := Parse(
		[]byte("[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n"),
		env("BSPUSH_SECURITY_TEST_KEY", "short"),
	)
	require.Errorf(t, err, "короткий test_key из окружения отвергается так же, как из файла")
	assert.Containsf(t, err.Error(), "security.test_key короче 32 байт", "отказ: %v", err)
}

// Пресеты из поставки обязаны проходить валидацию, когда ключ подписи задан:
// они попадают в DEB-пакет и в документацию как готовые к употреблению. Файлы
// TLS и ключи арендаторов пресета cluster — данные эксплуатанта: их подставляет
// окружение, как подставил бы и он сам, — и только ему: остальным пресетам те
// же переменные дописали бы TLS, которого в них нет, и проверялся бы уже не
// поставляемый файл.
func TestShippedPresetsAreValidOnceKeyIsSupplied(t *testing.T) {
	cert, key := tlsPair(t)
	for _, name := range []string{"standalone", "single", "cluster", "bitrix-env", "dev"} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile("../../configs/" + name + ".toml")
			require.NoErrorf(t, err, "пресет configs/%s.toml читается", name)
			vars := []string{"BSPUSH_SECURITY_KEY", "supplied-by-operator"}
			if name == "cluster" {
				vars = append(vars, "BSPUSH_LISTENER_0_TLS_CERT_FILE", cert, "BSPUSH_LISTENER_0_TLS_KEY_FILE", key,
					"BSPUSH_TENANT_0_KEY", "portal-a-key", "BSPUSH_TENANT_1_KEY", "portal-b-key")
			}

			cfg, _, err := Parse(src, env(vars...))

			require.NoErrorf(t, err, "пресет configs/%s.toml обязан быть валидным при заданном ключе", name)
			assert.NotEmptyf(t, cfg.Listeners, "пресет обязан объявлять хотя бы один слушатель")
			// Пределы соединений в поставке выключены: пресет не меняет
			// принимаемый трафик без решения эксплуатанта (ADR-0056).
			assert.Zerof(t, cfg.Limits.MaxConnections, "пресет %s не ограничивает соединения процесса", name)
			assert.Zerof(t, cfg.Limits.MaxConnectionsPerAddr, "пресет %s не ограничивает соединения адреса", name)
			// Предел заголовков в поставке — умолчание схемы (ADR-0061):
			// пресет, оставшийся на прежнем мегабайте, возвращал бы цену
			// разбора, от которой умолчание ушло.
			assert.Equalf(t, defaults().Server.MaxHeaderBytes, cfg.Server.MaxHeaderBytes,
				"server.max_header_bytes пресета %s — умолчание схемы", name)
		})
	}
}

// Пресет — шаблон, а не готовая к запуску конфигурация: без ключа подписи он
// обязан отклоняться. Плейсхолдер вместо пустого значения означал бы сервер,
// поднятый с общеизвестным ключом (ADR-0006). У cluster ключи — у арендаторов,
// и отказ называет их (аудит П8-12: прежние «…-please-rotate» поднимали
// кластер с ключами из документации).
func TestShippedTemplatePresetsRefuseToStartWithoutKey(t *testing.T) {
	for name, missing := range map[string]string{
		"standalone": "security.key", "single": "security.key", "bitrix-env": "security.key",
		"cluster": "tenant[0] (id = \"portal-a\"): key: ключ подписи пуст — задайте key в файле или переменную BSPUSH_TENANT_0_KEY",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse(mustRead(t, "../../configs/"+name+".toml"), noEnv)

			require.Errorf(t, err, "пресет configs/%s.toml без ключа обязан отклоняться", name)
			assert.Containsf(t, err.Error(), missing,
				"отказ обязан прямо называть недостающий ключ: %v", err)
		})
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	src, err := os.ReadFile(path)
	require.NoErrorf(t, err, "файл %s читается", path)
	return src
}

// Пресет bitrix-env встаёт под существующие upstream'ы nginx, поэтому его
// топология — часть контракта поставки (FR-46): шесть sub-портов 8010–8015 и
// два pub+rest-порта 9010–9011, как у push-server-multi с ID_SUB=5 и
// ID_PUB=1 (П2-02), все на одном адресе — WS_HOST оригинала, по умолчанию
// 127.0.0.1. Порядок слушателей — тоже контракт: по индексу их адреса
// переопределяет /etc/default/bsetup-pushd.
func TestBitrixEnvPresetTopology(t *testing.T) {
	src, err := os.ReadFile("../../configs/bitrix-env.toml")
	require.NoError(t, err)
	cfg, _, err := Parse(src, env("BSPUSH_SECURITY_KEY", "supplied-by-operator"))
	require.NoError(t, err)

	require.Lenf(t, cfg.Listeners, 8, "пресет bitrix-env обязан объявлять восемь слушателей: %+v", cfg.Listeners)
	want := []struct {
		address string
		routes  []string
	}{
		{"127.0.0.1:8010", []string{"sub"}},
		{"127.0.0.1:8011", []string{"sub"}},
		{"127.0.0.1:8012", []string{"sub"}},
		{"127.0.0.1:8013", []string{"sub"}},
		{"127.0.0.1:8014", []string{"sub"}},
		{"127.0.0.1:8015", []string{"sub"}},
		{"127.0.0.1:9010", []string{"pub", "rest"}},
		{"127.0.0.1:9011", []string{"pub", "rest"}},
	}
	for i, w := range want {
		assert.Equalf(t, w.address, cfg.Listeners[i].Address, "адрес listener[%d]", i)
		assert.Equalf(t, w.routes, cfg.Listeners[i].Routes, "маршруты listener[%d]", i)
	}
}

func containsSubstring(items []string, want string) bool {
	for _, s := range items {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}
