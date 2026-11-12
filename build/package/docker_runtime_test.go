package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Образ во время работы: его конфигурация по умолчанию, пользователь, пути,
// служебный слушатель и каталог данных. Сборка образа и его метки — в
// docker_test.go.

// Шаг 17 держит pub конфигурации пакета на loopback — внутри контейнера это
// его собственный loopback, и публикация снаружи была невозможна. У образа
// своя конфигурация по умолчанию: та же, что пресет standalone, но слушатель
// pub — на все адреса контейнера; закрывает его публикация порта на
// 127.0.0.1 хоста (deployment.md §3.2, NFR-21). Адрес слушателя по индексу
// через ENV образ не задаёт: переменная действовала бы и на смонтированный
// конфиг пользователя — у bitrix-env.toml пересекалась бы с 9010, а pub
// cluster.toml молча переезжал бы с 9000.
func TestImageHasItsOwnConfigWithPublicationOpenInsideTheContainer(t *testing.T) {
	for _, instruction := range dockerfile(t) {
		assert.Falsef(t, strings.HasPrefix(instruction, "ENV BSPUSH_LISTENER_"),
			"адрес слушателя по индексу задаёт конфиг образа, а не ENV: %s", instruction)
	}
	assert.Containsf(t, strings.Join(finalStage(t), "\n"), "EXPOSE 8080 9010 9090",
		"образ объявляет порты подписки, публикации и служебный")

	image, err := os.ReadFile(imageConfigSource)
	require.NoErrorf(t, err, "конфигурация образа обязана лежать в build/package/%s", imageConfigSource)
	preset, err := os.ReadFile(filepath.Join("..", "..", "configs", "standalone.toml"))
	require.NoError(t, err)

	got, _, err := config.Parse(image, keyEnv)
	require.NoErrorf(t, err, "конфигурация образа с ключом обязана проходить валидацию")
	want, _, err := config.Parse(preset, keyEnv)
	require.NoError(t, err)
	require.Lenf(t, want.Listeners, 2, "пресет standalone — два слушателя")
	want.Listeners[1].Address = "0.0.0.0:9010"
	for _, c := range []*config.Config{&got, &want} {
		if len(c.Security.TrustedProxies) == 0 {
			c.Security.TrustedProxies = nil
		}
	}

	assert.Equalf(t, want, got, "конфигурация образа — пресет standalone с pub на 0.0.0.0:9010 внутри контейнера")
}

// Финальный слой — distroless/static: в нём нет ни шелла, ни пакетного
// менеджера, но есть корневые сертификаты, нужные для TLS-подключения к
// managed Redis и СУБД. Ничего доустанавливать внутрь образа не требуется.
func TestDockerfileFinalStageInstallsNothing(t *testing.T) {
	stage := finalStage(t)

	assert.Containsf(t, stage[0], "distroless/static",
		"финальный слой обязан быть distroless/static, вышло: %s", stage[0])

	for _, instruction := range stage {
		assert.NotContainsf(t, instruction, "RUN ",
			"в финальном слое нет ни шелла, ни apt: инструкция %q там не выполнится вовсе", instruction)
	}
}

func TestDockerfileRunsUnprivileged(t *testing.T) {
	stage := strings.Join(finalStage(t), "\n")

	assert.Truef(t, strings.Contains(stage, ":nonroot") || strings.Contains(stage, "USER "),
		"образ обязан запускаться непривилегированным пользователем, слой:\n%s", stage)
}

// Пути внутри образа те же, что у DEB-пакета: диагностика по документации не
// должна зависеть от способа установки.
func TestDockerfileKeepsThePackagedPaths(t *testing.T) {
	stage := strings.Join(finalStage(t), "\n")

	// Смотреть надо на назначение COPY, а не на присутствие пути где-то в
	// слое: путь встречается и в ENTRYPOINT, и проверка «строка есть» не
	// заметила бы бинаря, положенного в корень образа.
	copies := map[string]string{}
	for _, instruction := range finalStage(t) {
		if !strings.HasPrefix(instruction, "COPY ") {
			continue
		}
		fields := strings.Fields(instruction)
		require.GreaterOrEqualf(t, len(fields), 3, "инструкция %q не похожа на COPY <источник> <назначение>", instruction)
		copies[fields[len(fields)-1]] = fields[len(fields)-2]
	}

	assert.Containsf(t, copies, installedBinary, "бинарь в образе обязан лежать по тому же пути, что в пакете: %v", copies)
	assert.Equalf(t, "build/package/"+imageConfigSource, copies[installedConfig],
		"в образ запекается своя конфигурация по умолчанию — по тому же пути, что conffile пакета")
	assert.Containsf(t, stage, "ENTRYPOINT [\""+installedBinary+"\"]",
		"ENTRYPOINT обязан быть самим бинарём: так docker run <образ> version работает без обвязки")
	assert.Containsf(t, stage, "\"serve\", \"-config\", \""+installedConfig+"\"",
		"команда по умолчанию обязана поднимать сервер на конфиге образа")
}

// В контейнере служебный слушатель обязан слушать не loopback: /healthz и
// /readyz спрашивает оркестратор снаружи, а умолчание конфигурации —
// 127.0.0.1:9090, и проба до него не дошла бы вовсе.
func TestDockerfileOpensObservabilityBeyondLoopback(t *testing.T) {
	stage := strings.Join(finalStage(t), "\n")

	assert.Containsf(t, stage, "ENV BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090",
		"образ обязан переопределять адрес служебного слушателя, слой:\n%s", stage)
}

// Каталог данных обязан приехать в образе и принадлежать непривилегированному
// пользователю: именованный том Docker наследует владельца и права из образа,
// а созданный им пустой каталог принадлежал бы root — драйвер sqlite не создал
// бы в нём файл базы вовсе.
func TestDockerfileOwnsTheStateDirectory(t *testing.T) {
	var copied bool
	for _, instruction := range finalStage(t) {
		if strings.HasPrefix(instruction, "COPY ") &&
			strings.HasSuffix(instruction, " "+stateDir) &&
			strings.Contains(instruction, "--chown=") {
			copied = true
		}
	}

	assert.Truef(t, copied,
		"в образе нет каталога %s с владельцем-непривилегированным пользователем:\n%s",
		stateDir, strings.Join(finalStage(t), "\n"))
}

// Контекст сборки не должен нести ни истории git, ни локальных баз данных:
// они попадают в сборочный слой целиком и остаются в кеше сборки.
func TestBuildContextExcludesRepositoryLitter(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", ".dockerignore"))
	require.NoErrorf(t, err, ".dockerignore обязан лежать в корне репозитория — рядом с контекстом сборки")

	ignored := strings.Fields(string(body))
	for _, pattern := range []string{".git", "bin", "dist", "data", "*.db"} {
		assert.Containsf(t, ignored, pattern, ".dockerignore обязан исключать %s из контекста сборки", pattern)
	}
}
