package packaging

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nginxBlocks — блоки ```nginx раздела 5 deployment.md по первой строке.
func nginxBlocks(t *testing.T) map[string]string {
	t.Helper()
	blocks := nginxBlocksBetween(t, "## 5. Интеграция с nginx", "## 6. Интеграция с PHP-модулем pull")
	require.GreaterOrEqualf(t, len(blocks), 5, "блоков nginx в §5 найдено %d", len(blocks))
	return blocks
}

// nginxBlocksBetween — блоки ```nginx между заголовками from и to (to пуст —
// до конца документа) по первой строке; повтор первой строки — ошибка
// документа: тест различает блоки только по ней.
func nginxBlocksBetween(t *testing.T, from, to string) map[string]string {
	t.Helper()
	doc := deploymentDoc(t)
	start := strings.Index(doc, from)
	require.Positivef(t, start, "в deployment.md нет заголовка %q", from)
	end := len(doc)
	if to != "" {
		end = strings.Index(doc, to)
		require.Greaterf(t, end, start, "в deployment.md нет заголовка %q после %q", to, from)
	}

	blocks := map[string]string{}
	var current []string
	inside := false
	for _, line := range strings.Split(doc[start:end], "\n") {
		switch {
		case line == "```nginx":
			inside, current = true, nil
		case inside && line == "```":
			require.NotContainsf(t, blocks, current[0], "первая строка блока nginx повторяется: %q", current[0])
			blocks[current[0]] = strings.Join(current, "\n")
			inside = false
		case inside:
			current = append(current, line)
		}
	}
	return blocks
}

var (
	locationRe  = regexp.MustCompile(`(?s)location\s+([^{]*)\{(.*?)\n\s*\}`)
	proxyPassRe = regexp.MustCompile(`proxy_pass\s+http://[a-z_]+(\S*);`)
	bodySizeRe  = regexp.MustCompile(`client_max_body_size\s+(\d+)([kKmMgG]?);`)
)

// Правила конфига nginx §5 держит сценарий test/nginx/run.sh в Docker; здесь
// их быстрая сверка без контейнера, чтобы правка документа не ждала CI.
// Каждый проксирующий location выставляет X-Forwarded-For; prefix-location
// передаёт путь в proxy_pass, потому что nginx отдаёт серверу нормализованный
// путь (ADR-0033); client_max_body_size на pub и rest больше умолчания
// limits.max_payload (defaultMaxPayload), чтобы лишнее отвергал сервер, а не
// nginx.
func TestDeploymentNginxBlocksKeepTheTrustBoundary(t *testing.T) {
	const internal = "# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется"
	blocks := nginxBlocks(t)
	require.Containsf(t, blocks, internal, "в §5 нет внутреннего блока")

	var proxied int
	for head, block := range blocks {
		for _, loc := range locationRe.FindAllStringSubmatch(block, -1) {
			pass := proxyPassRe.FindStringSubmatch(loc[2])
			if pass == nil {
				continue
			}
			proxied++
			where := strings.TrimSpace(loc[1])
			assert.Containsf(t, loc[2], "proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;",
				"location %s в «%s» не передаёт адрес клиента", where, head)
			assert.NotEmptyf(t, pass[1], "location %s в «%s»: proxy_pass без пути — nginx передал бы сырой путь", where, head)
			if strings.Contains(where, "/bitrix/pub/") || strings.Contains(where, "/bitrix/rest/") {
				size := bodySizeRe.FindStringSubmatch(loc[2])
				if assert.NotNilf(t, size, "location %s: нет client_max_body_size — умолчание nginx равно max_payload", where) {
					assert.Greaterf(t, nginxSize(t, size[1], size[2]), defaultMaxPayload,
						"location %s: client_max_body_size не больше max_payload", where)
				}
			}
		}
	}
	assert.GreaterOrEqualf(t, proxied, 4, "проксирующих location найдено %d — разбор блоков сломался", proxied)
}

// defaultMaxPayload — limits.max_payload по умолчанию (docs/configuration.md §5).
const defaultMaxPayload = 1 << 20

// nginxSize — размер в записи nginx (число с необязательным k, m или g) в байтах.
func nginxSize(t *testing.T, number, unit string) int {
	t.Helper()
	n, err := strconv.Atoi(number)
	require.NoErrorf(t, err, "размер nginx %s%s", number, unit)
	switch strings.ToLower(unit) {
	case "k":
		n <<= 10
	case "m":
		n <<= 20
	case "g":
		n <<= 30
	}
	return n
}

var (
	upstreamRe = regexp.MustCompile(`(?s)upstream\s+(\S+)\s*\{(.*?)\}`)
	serverRe   = regexp.MustCompile(`(?m)^\s*server\s+(\S+?)(?:\s+[^;]*)?;`)
)

// Upstream'ы nginx §5 — по одному серверу, и они совпадают со слушателями
// conffile пакета: подписка — его sub, публикация и /bitrix/rest/ — его pub и
// rest.
// Типовая установка (NFR-34) — пакет и nginx по §5 без правки ни того, ни
// другого; восемь портов bitrix-env — фрагмент conf.d и конфиг nginx самой
// роли (раздел 7).
func TestDeploymentNginxUpstreamsMatchThePackagedListeners(t *testing.T) {
	upstreams := map[string][]string{}
	for _, m := range upstreamRe.FindAllStringSubmatch(nginxBlocks(t)["# http { ... }"], -1) {
		for _, s := range serverRe.FindAllStringSubmatch(m[2], -1) {
			upstreams[m[1]] = append(upstreams[m[1]], s[1])
		}
	}
	cfg, _, err := load(layout(readSource(t, conffileSource),
		map[string]string{"tenants.d/default.toml": defaultTenantFile(testKey)}), nil)
	require.NoErrorf(t, err, "конфигурация пакета с порталом default")
	want := map[string][]string{}
	for _, l := range cfg.Listeners {
		name := "nodejs_pub"
		if slices.Contains(l.Routes, "sub") {
			name = "nodejs_sub"
		}
		want[name] = append(want[name], l.Address)
	}

	assert.Equalf(t, want, upstreams, "upstream'ы §5 — по одному серверу на слушателя conffile пакета")
}
