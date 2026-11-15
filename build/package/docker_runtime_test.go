package packaging

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Образ во время работы: его конфигурация по умолчанию, пользователь, пути,
// служебный слушатель и каталог данных. Сборка образа и его метки — в
// docker_test.go.

// imageLayout — /etc/bsetup-pushd образа: его основной файл, пустой conf.d и
// tenants.d/default.toml с порталом default без ключа.
func imageLayout(t *testing.T) fstest.MapFS {
	t.Helper()
	return layout(
		readSource(t, imageConfigSource),
		map[string]string{"tenants.d/default.toml": readSource(t, imageTenantSource)},
	)
}

// Конфигурация пакета держит слушателей на loopback — внутри контейнера это
// его собственный loopback, и ни подписка, ни публикация снаружи были бы
// невозможны. У образа своя конфигурация по умолчанию: режим standalone, как
// у пресета, но подписка и публикация — на все адреса контейнера; закрывает
// публикацию публикация порта на 127.0.0.1 хоста (deployment.md §3.2,
// NFR-21). Адрес слушателя по индексу через ENV образ не задаёт: переменная
// действовала бы и на смонтированный конфиг пользователя — pub cluster.toml
// молча переезжал бы с 9000.
func TestImageHasItsOwnConfigWithPublicationOpenInsideTheContainer(t *testing.T) {
	for _, instruction := range dockerfile(t) {
		assert.Falsef(t, strings.HasPrefix(instruction, "ENV BSPUSH_LISTENER_"),
			"адрес слушателя по индексу задаёт конфиг образа, а не ENV: %s", instruction)
	}
	assert.Containsf(t, strings.Join(finalStage(t), "\n"), "EXPOSE 8080 9010 9090",
		"образ объявляет порты подписки, публикации и служебный")

	got, warnings, err := load(imageLayout(t), map[string]string{"BSPUSH_TENANT_DEFAULT_KEY": testKey})
	require.NoErrorf(t, err, "конфигурация образа с ключом обязана проходить валидацию")
	preset, _, err := config.Parse([]byte(readSample(t, "standalone.toml")), func(name string) (string, bool) {
		if name == "BSPUSH_TENANT_DEFAULT_KEY" {
			return testKey, true
		}
		return "", false
	})
	require.NoError(t, err)
	want := settingsOf(preset)
	want.Listeners = []config.Listener{
		{Address: "0.0.0.0:8080", Routes: []string{config.RouteSub}},
		{Address: "0.0.0.0:9010", Routes: []string{config.RoutePub, config.RouteRest}},
	}

	assert.Equalf(t, want, settingsOf(got), "конфигурация образа — пресет standalone со слушателями на 0.0.0.0")
	assert.Equalf(t, []string{"conf.d/*.toml"}, got.Include, "фрагменты — conf.d, как у пакета")
	assert.Equalf(t, []string{"tenants.d/*.toml"}, got.Tenants.Include, "порталы — tenants.d, как у пакета")
	for _, w := range warnings {
		assert.Containsf(t, w, "0.0.0.0", "предупреждения образа — только о слушателях на всех адресах: %s", w)
	}
}

// Портал образа — default из tenants.d/default.toml с пустым ключом: без
// BSPUSH_TENANT_DEFAULT_KEY или …_KEY_FILE контейнер не стартует, и отказ
// называет обе переменные (ADR-0006). С любой из них — стартует. Источник
// арендаторов из таблицы (BSPUSH_TENANTS_SOURCE=sql) файлов арендаторов не
// читает, и пустой ключ портала образа ему не мешает: портал default тогда не
// действует вовсе, а о файле — предупреждение.
func TestImageRefusesWithoutDefaultKeyAndStartsWithEnvKey(t *testing.T) {
	_, _, err := load(imageLayout(t), nil)

	require.Errorf(t, err, "образ без ключа портала обязан отказывать")
	assert.Containsf(t, err.Error(), `арендатор "default" (`+etcDir+`/tenants.d/default.toml): key: ключ подписи пуст`,
		"отказ называет портал и его файл: %v", err)
	assert.Containsf(t, err.Error(), "BSPUSH_TENANT_DEFAULT_KEY либо BSPUSH_TENANT_DEFAULT_KEY_FILE",
		"отказ называет переменные ключа: %v", err)

	fsys := imageLayout(t)
	fsys["run/secrets/push-key"] = &fstest.MapFile{Data: []byte(testKey + "\n"), Mode: 0o400}
	for name, env := range map[string]map[string]string{
		"ключ переменной": {"BSPUSH_TENANT_DEFAULT_KEY": testKey},
		"ключ из секрета": {"BSPUSH_TENANT_DEFAULT_KEY_FILE": "/run/secrets/push-key"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := load(fsys, env)

			require.NoErrorf(t, err, "образ с ключом портала обязан стартовать")
			require.Lenf(t, cfg.TenantList, 1, "портал образа один: %+v", cfg.TenantList)
			assert.Equalf(t, testKey, cfg.TenantList[0].Key, "ключ портала default — из окружения")
		})
	}
	t.Run("арендаторы из таблицы", func(t *testing.T) {
		cfg, warnings, err := load(imageLayout(t), map[string]string{
			"BSPUSH_TENANTS_SOURCE": "sql", "BSPUSH_TENANTS_DSN": "/var/lib/bsetup-pushd/store.db",
		})

		require.NoErrorf(t, err, "при tenants.source = \"sql\" образ стартует без ключа портала default")
		assert.Emptyf(t, cfg.TenantList, "арендаторы — только из таблицы: %+v", cfg.TenantList)
		assert.Truef(
			t,
			slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "tenants.d/default.toml") }),
			"о файле портала, который не действует, — предупреждение:\n%s",
			joined(warnings),
		)
	})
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
	assert.Equalf(t, "build/package/"+imageTenantSource, copies[defaultTenantPath],
		"портал default образа — в tenants.d, как у пакета: при tenants.source = \"sql\" файл не читается")
	assert.Containsf(t, copies, etcConfD, "пустой conf.d — тот же каталог фрагментов, что у пакета: %v", copies)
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
