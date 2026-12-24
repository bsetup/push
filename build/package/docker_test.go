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

	imageConfigSource = "config/docker.toml"

	imageTenantSource = "config/docker-default.toml"
)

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
	assert.Containsf(t, joined, "-buildvcs=false", "флаги сборки — те же, что у build/linux")
	assert.Containsf(t, joined, "GOTOOLCHAIN=local",
		"тулчейн образа — закреплённый, а не скачанный по директиве go.mod посреди сборки")
}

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

func TestDockerfileStopsWithSIGTERMAndDeclaresNoVolume(t *testing.T) {
	stage := finalStage(t)

	assert.Containsf(t, stage, "STOPSIGNAL SIGTERM", "сигнал остановки задан явно")
	for _, instruction := range stage {
		assert.Falsef(t, strings.HasPrefix(instruction, "VOLUME "), "VOLUME плодит анонимные тома: %s", instruction)
	}
}

func TestDockerfileShipsLicenses(t *testing.T) {
	assert.Containsf(t, finalStage(t), "COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/",
		"образ обязан нести лицензию проекта и лицензии вкомпилированных модулей")
}
