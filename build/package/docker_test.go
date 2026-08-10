package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dockerfilePath = "Dockerfile"

// dockerfile — инструкции файла без комментариев и пустых строк, в порядке
// объявления. Продолжения строк (обратный слэш на конце) склеиваются: иначе
// многострочный go build выглядит четырьмя разными инструкциями.
func dockerfile(t *testing.T) []string {
	t.Helper()

	body, err := os.ReadFile(dockerfilePath)
	require.NoErrorf(t, err, "Dockerfile обязан лежать в %s (docs/deployment.md §3.1)", dockerfilePath)

	var instructions []string
	pending := ""
	for _, line := range strings.Split(string(body), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		pending += " " + strings.TrimSuffix(trimmed, "\\")
		if strings.HasSuffix(trimmed, "\\") {
			continue
		}
		instructions = append(instructions, strings.TrimSpace(pending))
		pending = ""
	}
	return instructions
}

// finalStage — инструкции после последнего FROM: то, из чего состоит
// выкатываемый образ.
func finalStage(t *testing.T) []string {
	t.Helper()

	all := dockerfile(t)
	last := 0
	for i, instruction := range all {
		if strings.HasPrefix(instruction, "FROM ") {
			last = i
		}
	}
	return all[last:]
}

func TestDockerfileBuildsTheSameStaticBinaryAsMake(t *testing.T) {
	joined := strings.Join(dockerfile(t), "\n")

	assert.Containsf(t, joined, "CGO_ENABLED=0",
		"образ обязан нести статический бинарь: с cgo он потащит libc целевого дистрибутива (NFR-27)")
	assert.Containsf(t, joined, "bsetup-push/internal/version.Version=",
		"версия обязана вшиваться через ldflags и в образе тоже (NFR-30)")
	assert.Containsf(t, joined, "-trimpath",
		"-trimpath задан и в make build: пути сборочной машины в бинаре не нужны")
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
	assert.Equalf(t, "configs/standalone.toml", copies[installedConfig],
		"в образ обязан запекаться пресет standalone: dev-пресет несёт захардкоженный ключ и включённый pprof")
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
	require.NoError(t, err, ".dockerignore обязан лежать в корне репозитория — рядом с контекстом сборки")

	ignored := strings.Fields(string(body))
	for _, pattern := range []string{".git", "bin", "dist", "data", "*.db"} {
		assert.Containsf(t, ignored, pattern, ".dockerignore обязан исключать %s из контекста сборки", pattern)
	}
}
