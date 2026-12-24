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

const nginxDoc = "deployment/nginx.md"

// nginxBlocks — блоки конфигурации nginx для установки из пакета.
func nginxBlocks(t *testing.T) map[string]string {
	t.Helper()
	blocks := nginxBlocksFromDoc(t, nginxDoc)
	require.GreaterOrEqualf(t, len(blocks), 5, "блоков nginx в %s найдено %d", nginxDoc, len(blocks))
	return blocks
}

// nginxBlocksFromDoc индексирует блоки nginx по первой строке.
func nginxBlocksFromDoc(t *testing.T, name string) map[string]string {
	t.Helper()

	blocks := map[string]string{}
	var current []string
	var fence string
	for line := range strings.SplitSeq(readPublicDoc(t, name), "\n") {
		switch {
		case fence == "" && strings.HasPrefix(line, "```"):
			fence = line
		case fence != "" && line == "```":
			if fence == "```nginx" {
				require.NotEmptyf(t, current, "%s: пустой блок nginx", name)
				head := current[0]
				require.NotEmptyf(t, strings.TrimSpace(head), "%s: пустая первая строка блока nginx", name)
				require.NotContainsf(t, blocks, head, "%s: первая строка блока nginx повторяется: %q", name, head)
				blocks[head] = strings.Join(current, "\n")
				current = current[:0]
			}
			fence = ""
		case fence == "```nginx":
			current = append(current, line)
		}
	}
	require.NotEqualf(t, "```nginx", fence, "%s: незакрытый блок nginx", name)
	return blocks
}

var (
	locationRe  = regexp.MustCompile(`(?s)location\s+([^{]*)\{(.*?)\n\s*\}`)
	proxyPassRe = regexp.MustCompile(`proxy_pass\s+http://[a-z_]+(\S*);`)
	bodySizeRe  = regexp.MustCompile(`client_max_body_size\s+(\d+)([kKmMgG]?);`)
)

// Правила nginx для установки из пакета проверяет test/nginx/run.sh в
// Docker; здесь их быстрая сверка без контейнера.
// Каждый проксирующий location выставляет X-Forwarded-For; prefix-location
// передаёт путь в proxy_pass, потому что nginx отдаёт серверу нормализованный
// путь (ADR-0033); client_max_body_size на pub и rest больше умолчания
// limits.max_payload (defaultMaxPayload), чтобы лишнее отвергал сервер, а не
// nginx.
func TestDeploymentNginxBlocksKeepTheTrustBoundary(t *testing.T) {
	const internal = "# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется"
	blocks := nginxBlocks(t)
	require.Containsf(t, blocks, internal, "в %s нет внутреннего блока", nginxDoc)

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

// defaultMaxPayload — limits.max_payload по умолчанию (site/content/docs/configuration/params.md).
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

// Upstream'ы из nginx.md совпадают со слушателями conffile: подписка —
// его sub, публикация и /bitrix/rest/ — его pub и rest. Типовая установка
// (NFR-34) не правит их; у bitrix-env свой фрагмент и свой nginx (migration.md).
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

	assert.Equalf(t, want, upstreams, "upstream'ы %s — по одному серверу на слушателя conffile пакета", nginxDoc)
}
