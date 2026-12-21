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

const (
	multitenancyDoc = "deployment/multitenancy.md"
	clusterDoc      = "deployment/cluster.md"
)

// scenarioNginxViolations — нарушения в образцах nginx и число проксирующих
// location. Правила те же, что проверяет
// TestDeploymentNginxBlocksKeepTheTrustBoundary. Для префиксного location
// сверх того хвост пути proxy_pass совпадает с путём location: nginx подменяет
// совпавшую часть пути этим URI, и опечатка в нём (subws вместо sub) отправила
// бы подписку на чужой маршрут. Регулярный location — исключение из правила
// «proxy_pass с путём»: nginx запрещает URI в proxy_pass такого location и
// отдаёт серверу сырой путь; неканонический путь сервер отвергает сам, `400`
// (ADR-0033).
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

// Образцы для нескольких порталов и кластера сверяются без контейнера.
func TestDeploymentScenarioNginxBlocksKeepTheTrustBoundary(t *testing.T) {
	blocks := nginxBlocksFromDoc(t, multitenancyDoc)
	require.Lenf(t, blocks, 2, "блоки nginx в %s", multitenancyDoc)
	cluster := nginxBlocksFromDoc(t, clusterDoc)
	require.Lenf(t, cluster, 1, "блоки nginx в %s", clusterDoc)
	for head, block := range cluster {
		require.NotContainsf(t, blocks, head, "%s и %s повторяют маркер %q", multitenancyDoc, clusterDoc, head)
		blocks[head] = block
	}

	violations, proxied := scenarioNginxViolations(t, blocks)

	assert.Emptyf(t, violations, "блоки nginx в %s и %s нарушают правила %s", multitenancyDoc, clusterDoc, nginxDoc)
	assert.GreaterOrEqualf(t, proxied, 5, "проксирующих location найдено %d — разбор блоков сломался", proxied)
}

func TestClusterNginxRoutesPublishAndRESTToOneUpstream(t *testing.T) {
	const marker = "map $http_upgrade $connection_upgrade {"
	blocks := nginxBlocksFromDoc(t, clusterDoc)
	require.Containsf(t, blocks, marker, "в %s нет облачного блока nginx", clusterDoc)
	locations := locationRe.FindAllStringSubmatch(blocks[marker], -1)

	for _, path := range []string{"/pub/", "/rest/", "/portal-a/pub/", "/portal-a/rest/"} {
		t.Run(path, func(t *testing.T) {
			// В этом образце регулярные location проверяются по порядку,
			// а непринятый путь попадает в префиксный location /.
			var upstream string
			for _, loc := range locations {
				where := strings.TrimSpace(loc[1])
				fields := strings.Fields(where)
				switch {
				case len(fields) == 2 && fields[0] == "~":
					pattern, err := regexp.Compile(fields[1])
					require.NoErrorf(t, err, "недопустимое регулярное выражение location %s", where)
					if !pattern.MatchString(path) {
						continue
					}
				case where == "/":
					// nginx использует префикс только без совпадения регулярного location.
				default:
					t.Fatalf("проверка не поддерживает location %s в %s", where, clusterDoc)
				}
				target := proxyTargetRe.FindStringSubmatch(loc[2])
				require.NotNilf(t, target, "location %s не проксирует %s", where, path)
				upstream = target[1]
				if where != "/" {
					break
				}
			}
			assert.Equalf(t, "bsetup_push_pub", upstream, "запрос %s не должен балансироваться по подписчикам", path)
		})
	}
}

// Проверка ловит ошибку копирования: location подписки, отправленный на
// маршрут subws вместо sub.
func TestScenarioNginxRulesCatchWrongProxyPassTail(t *testing.T) {
	blocks := nginxBlocksFromDoc(t, multitenancyDoc)
	const good = "proxy_pass http://127.0.0.1:880/portal-a/bitrix/sub/;"
	var mutated bool
	for head, block := range blocks {
		if strings.Contains(block, good) {
			blocks[head] = strings.Replace(block, good, "proxy_pass http://127.0.0.1:880/portal-a/bitrix/subws/;", 1)
			mutated = true
			break
		}
	}
	require.Truef(t, mutated, "в %s нет location подписки с %q — нечего портить", multitenancyDoc, good)

	violations, _ := scenarioNginxViolations(t, blocks)

	require.Lenf(t, violations, 1, "ожидалась одна находка о хвосте пути, найдено %v", violations)
	assert.Containsf(t, violations[0], "не совпадает с путём location", "находка не о хвосте пути")
}
