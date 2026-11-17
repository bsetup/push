package packaging

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	// proxyTargetRe — адрес proxy_pass: хост или имя upstream'а, затем путь (URI).
	proxyTargetRe = regexp.MustCompile(`proxy_pass\s+https?://([^/\s;]+)(/\S*)?;`)
	// publishLocationRe — location, до которого доходят публикации: pub или rest
	// отдельным словом пути или в регулярном выражении.
	publishLocationRe = regexp.MustCompile(`\b(pub|rest)\b`)
)

// scenarioNginxViolations — нарушения правил §5 в блоках nginx раздела 12 и
// число проксирующих location. Правила те же, что у TestDeploymentNginxBlocks-
// KeepTheTrustBoundary: адрес клиента в каждом location, путь в proxy_pass
// (nginx отдаёт серверу нормализованный путь, ADR-0033), client_max_body_size
// на pub и rest больше max_payload. Для префиксного location сверх того хвост
// пути proxy_pass совпадает с путём location: nginx подменяет совпавшую часть
// пути этим URI, и опечатка в нём (subws вместо sub) отправила бы подписку на
// чужой маршрут. Регулярный location — исключение из правила «proxy_pass с
// путём»: nginx запрещает URI в proxy_pass такого location и отдаёт серверу
// сырой путь; неканонический путь сервер отвергает сам, `400` (ADR-0033).
func scenarioNginxViolations(t *testing.T, blocks map[string]string) (violations []string, proxied int) {
	t.Helper()
	for head, block := range blocks {
		for _, loc := range locationRe.FindAllStringSubmatch(block, -1) {
			target := proxyTargetRe.FindStringSubmatch(loc[2])
			if target == nil {
				continue
			}
			proxied++
			where := strings.TrimSpace(loc[1])
			fields := strings.Fields(where)
			path := fields[len(fields)-1]
			regex := fields[0] == "~" || fields[0] == "~*"
			bad := func(format string, args ...any) {
				violations = append(violations, fmt.Sprintf("location %s в «%s»: %s", where, head, fmt.Sprintf(format, args...)))
			}

			if !strings.Contains(loc[2], "proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;") {
				bad("не передаёт адрес клиента")
			}
			switch uri := target[2]; {
			case regex && uri != "":
				bad("proxy_pass с путём %q — nginx такого не принимает в регулярном location", uri)
			case !regex && uri == "":
				bad("proxy_pass без пути — nginx передал бы сырой путь")
			case !regex && !strings.HasSuffix(uri, path):
				bad("хвост пути proxy_pass %q не совпадает с путём location %q", uri, path)
			}
			if publishLocationRe.MatchString(where) {
				size := bodySizeRe.FindStringSubmatch(loc[2])
				if size == nil {
					bad("нет client_max_body_size — умолчание nginx равно max_payload")
				} else if nginxSize(t, size[1], size[2]) <= defaultMaxPayload {
					bad("client_max_body_size не больше max_payload")
				}
			}
		}
	}
	return violations, proxied
}

// Блоки nginx раздела 12 — образцы сценариев; конфиг раздела 5 проверяет Docker
// (make test/nginx), эти — быстрая сверка без контейнера.
func TestDeploymentScenarioNginxBlocksKeepTheTrustBoundary(t *testing.T) {
	blocks := nginxBlocksBetween(t, "## 12. Сценарии эксплуатации", "")
	require.GreaterOrEqualf(t, len(blocks), 3, "блоков nginx в §12 найдено %d", len(blocks))

	violations, proxied := scenarioNginxViolations(t, blocks)

	assert.Emptyf(t, violations, "блоки nginx раздела 12 нарушают правила раздела 5")
	assert.GreaterOrEqualf(t, proxied, 5, "проксирующих location найдено %d — разбор блоков сломался", proxied)
}

// Проверка ловит ошибку копирования: location подписки, отправленный на
// маршрут subws, как было в §12.5.
func TestScenarioNginxRulesCatchWrongProxyPassTail(t *testing.T) {
	blocks := nginxBlocksBetween(t, "## 12. Сценарии эксплуатации", "")
	const good = "proxy_pass http://127.0.0.1:880/portal-a/bitrix/sub/;"
	var mutated bool
	for head, block := range blocks {
		if strings.Contains(block, good) {
			blocks[head] = strings.Replace(block, good, "proxy_pass http://127.0.0.1:880/portal-a/bitrix/subws/;", 1)
			mutated = true
		}
	}
	require.Truef(t, mutated, "в §12 нет location подписки с %q — нечего портить", good)

	violations, _ := scenarioNginxViolations(t, blocks)

	require.Lenf(t, violations, 1, "ожидалась одна находка о хвосте пути, найдено %v", violations)
	assert.Containsf(t, violations[0], "не совпадает с путём location", "находка не о хвосте пути")
}
