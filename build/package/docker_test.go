package packaging

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

const (
	dockerfilePath = "Dockerfile"
	// imageConfigSource — конфигурация образа по умолчанию.
	imageConfigSource = "config/docker.toml"
)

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

// П10-14: buildx linux/amd64 на машине arm64 падал «exec format error» —
// сборочный слой запускался под целевой платформой. Сборка идёт под
// платформой сборочной машины и кросс-компилирует под целевую: эмуляции не
// нужно ни для одной архитектуры манифеста.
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

// Базы закреплены по digest (П1-06, П10-12): тег плавает, и образ одного
// коммита собирался бы из разных баз. Тег golang — тот же патч, что
// toolchain в go.mod.
func TestDockerfilePinsBaseImagesByDigest(t *testing.T) {
	gomod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	require.NoError(t, err)
	toolchain := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindSubmatch(gomod)
	require.NotNil(t, toolchain, "go.mod обязан закреплять тулчейн")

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
		"финальный слой — distroless/static на Debian 13 (П10-12: у debian12 — tzdata DLA-4792-1)")
}

// П10-12: OCI-метки — версия и коммит видны в реестре и в docker inspect без
// запуска образа; source связывает образ ghcr.io с репозиторием.
func TestDockerfileLabelsTheImage(t *testing.T) {
	stage := strings.Join(finalStage(t), "\n")

	for label, value := range map[string]string{
		"org.opencontainers.image.title":    `"bsetup-pushd"`,
		"org.opencontainers.image.version":  `"${VERSION}"`,
		"org.opencontainers.image.revision": `"${REVISION}"`,
		"org.opencontainers.image.created":  `"${CREATED}"`,
		"org.opencontainers.image.source":   `"https://github.com/bsetup/push"`,
		"org.opencontainers.image.licenses": `"MIT"`,
	} {
		assert.Containsf(t, stage, label+"="+value, "метка %s=%s", label, value)
	}
}

// Образ останавливается тем же SIGTERM, что и юнит, — мягкая остановка с
// SERVER_RESTART (ADR-0007). VOLUME не объявлен сознательно: анонимный том
// на каждый docker run без -v остаётся висеть после docker rm, а каталог
// данных нужен только store.driver = "sqlite" — том подключают явно (§3.2).
func TestDockerfileStopsWithSIGTERMAndDeclaresNoVolume(t *testing.T) {
	stage := finalStage(t)

	assert.Containsf(t, stage, "STOPSIGNAL SIGTERM", "сигнал остановки задан явно")
	for _, instruction := range stage {
		assert.Falsef(t, strings.HasPrefix(instruction, "VOLUME "), "VOLUME плодит анонимные тома: %s", instruction)
	}
}

// Б7 (П10-13): в образе — LICENSE и THIRD_PARTY_LICENSES, по тому же пути,
// что в пакете.
func TestDockerfileShipsLicenses(t *testing.T) {
	assert.Containsf(t, finalStage(t), "COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/",
		"образ обязан нести лицензию проекта и лицензии вкомпилированных модулей")
}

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
	require.NoError(t, err, "конфигурация образа с ключом обязана проходить валидацию")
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
	require.NoError(t, err, ".dockerignore обязан лежать в корне репозитория — рядом с контекстом сборки")

	ignored := strings.Fields(string(body))
	for _, pattern := range []string{".git", "bin", "dist", "data", "*.db"} {
		assert.Containsf(t, ignored, pattern, ".dockerignore обязан исключать %s из контекста сборки", pattern)
	}
}
