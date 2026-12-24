package packaging

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	dockerfilePath = "Dockerfile"
	// imageConfigSource — конфигурация образа по умолчанию.
	imageConfigSource = "config/docker.toml"
	// imageTenantSource — tenants.d/default.toml образа: портал default без
	// ключа, ключ — переменной.
	imageTenantSource = "config/docker-default.toml"
)

// dockerfile — инструкции файла без комментариев и пустых строк, в порядке
// объявления. Продолжения строк (обратный слэш на конце) склеиваются: иначе
// многострочный go build выглядит четырьмя разными инструкциями.
func dockerfile(t *testing.T) []string {
	t.Helper()

	body, err := os.ReadFile(dockerfilePath)
	require.NoErrorf(t, err, "Dockerfile обязан лежать в %s (site/content/docs/deployment/docker.md)", dockerfilePath)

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
	assert.Containsf(t, joined, "bsetup-push/internal/version.Version=${VERSION}",
		"версия обязана вшиваться через ldflags и в образе тоже (NFR-30)")
	assert.Containsf(t, joined, "-trimpath",
		"-trimpath задан и в make build: пути сборочной машины в бинаре не нужны")
	// ADR-0047: бинарь образа совпадает с бинарём build/linux байт в байт —
	// те же флаги, без отметки VCS (в контексте сборки нет .git).
	assert.Containsf(t, joined, "-buildvcs=false", "флаги сборки — те же, что у build/linux")
	assert.Containsf(t, joined, "GOTOOLCHAIN=local",
		"тулчейн образа — закреплённый, а не скачанный по директиве go.mod посреди сборки")
}

// Сборочный слой идёт на платформе сборочной машины ($BUILDPLATFORM) и
// кросс-компилирует под целевую: запуск под целевой платформой дал бы «exec
// format error» у buildx linux/amd64 на машине arm64. Эмуляции не нужно ни для
// одной архитектуры манифеста.
func TestDockerfileCrossCompilesOnTheBuildPlatform(t *testing.T) {
	all := dockerfile(t)

	assert.Truef(t, strings.HasPrefix(all[0], "FROM --platform=$BUILDPLATFORM "),
		"сборочный слой обязан идти на $BUILDPLATFORM, вышло: %s", all[0])
	joined := strings.Join(all, "\n")
	assert.Containsf(t, joined, "ARG TARGETOS TARGETARCH", "целевая платформа приходит от buildx")
	assert.Containsf(t, joined, "GOOS=$TARGETOS GOARCH=$TARGETARCH", "go build кросс-компилирует под целевую платформу")
	for _, instruction := range finalStage(t) {
		assert.NotContainsf(t, instruction, "RUN ", "финальный слой без RUN — ему не нужна эмуляция: %q", instruction)
	}
}

// Базы закреплены по digest: тег плавает, и образ одного
// коммита собирался бы из разных баз. Тег golang — тот же патч, что
// toolchain в go.mod.
func TestDockerfilePinsBaseImagesByDigest(t *testing.T) {
	gomod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	require.NoError(t, err)
	toolchain := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindSubmatch(gomod)
	require.NotNilf(t, toolchain, "go.mod обязан закреплять тулчейн")

	pinned := regexp.MustCompile(`^FROM (--platform=\S+ )?(\S+):(\S+)@sha256:[0-9a-f]{64}( AS \S+)?$`)
	var froms int
	for _, instruction := range dockerfile(t) {
		if !strings.HasPrefix(instruction, "FROM ") {
			continue
		}
		froms++
		m := pinned.FindStringSubmatch(instruction)
		if !assert.NotNilf(t, m, "база не закреплена по digest: %s", instruction) {
			continue
		}
		if m[2] == "golang" {
			assert.Equalf(t, string(toolchain[1]), m[3], "тег golang — патч toolchain из go.mod")
		}
	}
	assert.Equalf(t, 2, froms, "два слоя: сборка и финальный")
	assert.Containsf(t, finalStage(t)[0], "distroless/static-debian13:nonroot@",
		"финальный слой — distroless/static на Debian 13 (у debian12 — tzdata DLA-4792-1)")
}

// OCI-метки — версия и коммит видны в реестре и в docker inspect без
// запуска образа; source связывает образ ghcr.io с репозиторием.
func TestDockerfileLabelsTheImage(t *testing.T) {
	stage := strings.Join(finalStage(t), "\n")

	for label, value := range map[string]string{
		"org.opencontainers.image.title":         `"bsetup-pushd"`,
		"org.opencontainers.image.version":       `"${VERSION}"`,
		"org.opencontainers.image.revision":      `"${REVISION}"`,
		"org.opencontainers.image.created":       `"${CREATED}"`,
		"org.opencontainers.image.source":        `"https://github.com/bsetup/push"`,
		"org.opencontainers.image.documentation": `"https://github.com/bsetup/push/blob/main/site/content/docs/deployment/README.md"`,
		"org.opencontainers.image.licenses":      `"MIT"`,
	} {
		assert.Containsf(t, stage, label+"="+value, "метка %s=%s", label, value)
	}
}

// Образ останавливается тем же SIGTERM, что и юнит: мягкая остановка с
// SERVER_RESTART (ADR-0007). VOLUME не объявлен: анонимный том на каждый
// docker run без -v остаётся висеть после docker rm, а каталог данных нужен
// только store.driver = "sqlite", и том подключают явно
// (site/content/docs/deployment/docker.md).
func TestDockerfileStopsWithSIGTERMAndDeclaresNoVolume(t *testing.T) {
	stage := finalStage(t)

	assert.Containsf(t, stage, "STOPSIGNAL SIGTERM", "сигнал остановки задан явно")
	for _, instruction := range stage {
		assert.Falsef(t, strings.HasPrefix(instruction, "VOLUME "), "VOLUME плодит анонимные тома: %s", instruction)
	}
}

// В образе — LICENSE и THIRD_PARTY_LICENSES, по тому же пути,
// что в пакете.
func TestDockerfileShipsLicenses(t *testing.T) {
	assert.Containsf(t, finalStage(t), "COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/",
		"образ обязан нести лицензию проекта и лицензии вкомпилированных модулей")
}
