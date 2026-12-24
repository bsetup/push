# Артефакты поставки

## Сборка пакетов

Из корня репозитория запустите подходящую команду:

- `make package/deb` — все четыре пакета.
- `make package/deb DEB_DISTS=trixie ARCHS=arm64 VERSION=1.0.0` — только пакет для Debian 13
  на `arm64` с указанной версией.
- `make build/linux` — только исполняемые файлы.

Результаты лежат в `dist/`. На Debian без Docker используйте `make package/deb DEB_SEAL=local`:
пакет запечатает системный `dpkg-deb`.

`package/deb` вызывает `build/linux` для кросс-сборки статического бинаря под выбранные архитектуры
и запечатывает дерево пакета через `dpkg-deb`; исходного пакета Debian (`.dsc`) не появляется —
почему, разобрано в [ADR-0030](../adr/0030-deb-from-staged-tree.md). По умолчанию `dpkg-deb`
берётся из образа Debian того же дистрибутива, закреплённого по digest: у разработчика и в CI
он один, и пакет одного коммита совпадает байт в байт ([ADR-0047](../adr/0047-release-from-tag.md)).
Дерево уходит в контейнер архивом через стандартный ввод, а не монтированием, поэтому сборка
работает из любого каталога, в том числе не расшаренного в Docker на macOS.

Один и тот же бинарный артефакт годится для Debian 12 и 13 — у него нет динамических зависимостей,
которые могли бы разойтись между `bookworm` и `trixie`, — и это ровно тот файл, что уходит в выпуск
(`bsetup-pushd-<версия>-linux-<арх>`). Пакеты различаются только ревизией, несущей кодовое имя
дистрибутива:

```
dist/bsetup-pushd_1.0.0-1~bookworm1_amd64.deb
dist/bsetup-pushd_1.0.0-1~bookworm1_arm64.deb
dist/bsetup-pushd_1.0.0-1~trixie1_amd64.deb
dist/bsetup-pushd_1.0.0-1~trixie1_arm64.deb
```

Версия пакета выводится из версии продукта — той же строки, что печатает `bsetup-pushd version`:
`1.0.0` → `1.0.0-1~bookworm1`, кандидат `1.0.0-rc.1` → `1.0.0~rc.1-1~bookworm1` (`~` сортируется
раньше пустоты, и кандидат младше выпуска). Ревизию дистрибутива показывает `dpkg -s bsetup-pushd`,
сам бинарь печатает версию продукта — одну на обоих дистрибутивах и в образе. `bookworm` в
суффиксе dpkg сортируется раньше `trixie`, поэтому пакет trixie той же версии считается новее.

## Lintian и скрипты пакета

`lintian` по пакетам чист, кроме трёх сознательных замечаний — они подавлены файлом
`/usr/share/lintian/overrides/bsetup-pushd` с причиной и указателем на файл у каждого: статический
бинарь (NFR-27), отсутствие man-страницы (справка — `bsetup-pushd -h`) и права `0640` у основного
файла ([права файлов](../../site/content/docs/deployment/debian.md)). Запуском и остановкой юнита
maintainer-скрипты
управляют через `deb-systemd-invoke`,
автозапуском — через `deb-systemd-helper` по правилам `dh_installsystemd`; оба из
`init-system-helpers`, который в bookworm и trixie `Essential: yes`, — зависимость сверх `passwd` не
нужна. `systemctl` остаётся для `daemon-reload` и для `is-active`, который только спрашивает:
работает ли сервис после установки и проверять ли на апгрейде конфигурацию перед перезапуском.
Проверка — `make lint/deb`.

Всё, что уезжает на целевую машину, лежит в [`build/package/`](../../build/package): юнит systemd,
основные файлы
пакета и образа (`config/`), conffile `logrotate/`, `Dockerfile` и каталог `deb/` с исходниками
пакета, а в корне — `THIRD_PARTY_LICENSES`; образцы `conf.d` и `tenants.d` — в `configs/`.
Предметных Go-пакетов поставка не заводит — зато заводит тесты.

**Дерево пакета собирается без dpkg.** `build/package/deb/build.sh` разделён на подкоманды:
`stage` раскладывает дерево обычными файловыми операциями (`stage.sh`), `deb` запечатывает его
`dpkg-deb` закреплённого образа Debian, `debversion` печатает версию пакета
([ADR-0030](../adr/0030-deb-from-staged-tree.md), [ADR-0047](../adr/0047-release-from-tag.md)).
Тесты
зовут только `stage`, поэтому состав пакета, права, `DEBIAN/control`, список `conffiles`, суммы
`md5sums` и тексты maintainer-скриптов проверяются обычным `go test` на любой машине — без dpkg,
Docker и сети. Тесты живут в том же каталоге пакетом `packaging`, в котором нет ни одного
не-тестового файла: проверять здесь нечего, кроме файлов поставки.

**Что именно пришпилено тестами** (`build/package/*_test.go`):

| Тест | Что удерживает |
|---|---|
| `systemd_test.go`, `systemd_sandbox_test.go` | пути и подкоманды в `ExecStart`/`ExecStartPre`/`ExecReload`, `RuntimeDirectory` `0700` для передачи окружения, непривилегированный пользователь, `ProtectSystem=strict` с `ReadWritePaths`, `LimitNOFILE` выше планки NFR-23, `StartLimit*`, которые успевают сработать, `TimeoutStopSec` против бюджета остановки, `GOMEMLIMIT` только парой с `MemoryMax`, песочница ключ за ключом; ключ юнита без смыслового теста — красный |
| `deb_test.go`, `deb_repro_test.go` | состав дерева целиком (лишний файл — красный тест), режимы, версия dpkg из версии продукта, архитектура в `control` и ELF бинаря, единственная зависимость `passwd`, `conffiles` = содержимое `/etc`, `md5sums`, copyright в DEP-5; mtime и дата changelog — `SOURCE_DATE_EPOCH`, независимость от umask, `Installed-Size` по размерам файлов |
| `conffile_test.go`, `layout_test.go` | ключи conffile — закрытый список с причиной у каждого; conffile с порталом `tenants.d` — режим standalone с парой на loopback, `include` и `[tenants] include` (через `config.LoadFS` на раскладке `/etc/bsetup-pushd`); два conffile'а заморожены суммами |
| `deb_scripts_test.go`, `deb_postinst_test.go`, `deb_removal_test.go` | ветки `case` maintainer-скриптов: группа отдельно от пользователя, права и владелец `/var/lib` и `/var/log`, `postinst` не правит conffile и берёт ключ из `/dev/urandom`, `systemctl` и `deb-systemd-invoke` — только при живом systemd, автозапуск — `deb-systemd-helper` (маска при удалении, снятие при вычистке), `postrm` чистит данные, `conf.d` и `tenants.d` только на `purge` |
| `deb_postinst_run_test.go`, `deb_postinst_tenant_test.go`, `deb_postinst_systemd_test.go`, `deb_postinst_upgrade_test.go`, `deb_postinst_retry_test.go` | `postinst configure` и `postrm` исполняются на подменном корне с подменными `chown`, `chmod`, `useradd`, `install`, `od`, `systemctl`, `systemd-run`, `deb-systemd-helper`, `deb-systemd-invoke` и `policy-rc.d`: основной файл отдан группе сервиса, `conf.d` и `tenants.d` — `2750`, портал `default` с 64 знаками hex — только при первой установке и без чужих файлов, включение и старт по правилам `dh_installsystemd`, отказ старта — отказ установки; апгрейд работающего сервиса проверяет конфигурацию командой `ExecStartPre` под пользователем и окружением юнита до `try-restart` (stdin закрыт, stdout — в никуда, `--collect`), отказ проверки и перезапуска — отказ настройки, повтор после отказа — `reset-failed` и `start`, отключённый юнит и запрет `policy-rc.d` (только 101) названы, метки снимает любая удачная настройка и не по ссылкам; вычистка снимает каталоги и состояние юнита |
| `samples_test.go` | образец `conf.d/bitrix-env.toml` поверх conffile — восемь слушателей с парой пакета, копия с `WS_HOST` — только предупреждения о частоте публикации вне loopback (NFR-35); образец портала без ключа и без способа защиты публикации отвергается |
| `lintian_test.go` | подавления lintian — закрытый список тегов, у каждого причина и указатель на файл |
| `licenses_test.go` | каждый модуль `go list -deps` сборки `linux/amd64` и `linux/arm64` — в `THIRD_PARTY_LICENSES` с той же версией и ничего лишнего, тексты у каждой записи, ссылка на исходники MPL-2.0, лицензия стандартной библиотеки Go |
| `docker_test.go`, `docker_runtime_test.go` | `$BUILDPLATFORM` и кросс-компиляция, базы по digest (тег golang = toolchain), флаги как у `build/linux`, метки OCI, `STOPSIGNAL`, нет `VOLUME` и `RUN` в финальном слое, лицензии, те же пути, что в пакете, раскладка `conf.d` и `tenants.d`, слушатели образа; без ключа портала образ отказывает, с переменной или файлом ключа — стартует, при `tenants.source = "sql"` — и без ключа |
| `release_test.go`, `release_flow_test.go` | `make release` отказывает без тега, с двумя тегами, на кривом теге, на грязном дереве и в `git worktree` — до сборки; версия выпуска — тег без «v»; самопроверка набора (пакеты, образ, SBOM) на подменных `make`, `go` и `docker` останавливает выпуск без `SHA256SUMS` |
| `docs_test.go`, `docs_nginx_test.go` | [Состав пакета](../../site/content/docs/deployment/debian.md#состав-пакета) сверяется с собранным деревом, upstream'ы [nginx](../../site/content/docs/deployment/nginx.md) — со слушателями conffile |
| `workflows_test.go` | workflow CI: `persist-credentials: false` у каждого checkout, образы сервисов по digest и в [реестре образов](../dependencies/tools.md#51-инструменты-выпуска), ночной скан пакетов базы образа без порога по степени, в выпуске — то же по архиву, порядок выкладки «черновик → образ версии → публикация → latest» |
| `cmd/bsetup-pushd/packaging_test.go` | командная строка `ExecStartPre` — настоящая подкоманда CLI на раскладке пакета, а образ без ключа портала и пакет без файлов порталов отвергаются (ADR-0006, ADR-0073) |

**Чего тесты не заменяют.** Установку пакета, `systemctl`, перечитывание, апгрейд и `purge`
проверяет живой systemd на Debian 12 и 13, образ — запуск, конфиги nginx и compose — сами nginx и
Docker Compose. Это цели в контейнерах; каждая проверка в них печатает `OK` или `FAIL`, прогон
кончается числом `FAIL`, любой `FAIL` — ненулевой код выхода. Уязвимости образа — trivy
(`make scan/image`, `make scan/oci`). Цели — job'ы
[CI](ci.md#11-ci-и-его-повтор-на-этой-машине) и повторяются `scripts/ci-local.sh`.

| Цель | Что проверяет |
|---|---|
| `make test/deb` | `test/acceptance/deb-lifecycle.sh` под systemd с `--network none` — половина проверки, NFR-28 требует установки без сети; в образе стенда нет `procps`: `kill` и `ps` ни скриптам пакета, ни юниту не нужны. **Установка:** сервис включён и запущен, `tenants.d/default.toml` — `0640 root:bsetup-pushd` с ключом в 64 знака hex, `conf.d` и `tenants.d` — `2750`, `/etc/default/bsetup-pushd` нет, `/readyz` отвечает, ключ портала подписывает подписку; портал без ключа упирается в `StartLimitBurst`; песочница — `systemd-analyze security` и пробы. **Перечитывание** (`systemctl reload`, `MainPID` прежний): второй портал без `publish_auth` — `reload` и проверка конфигурации повторной установкой (`dpkg -i`, пакет `iF`) отказывают, называя портал, работает прежний процесс с прежним набором (FR-62); `basic` у обоих — портал добавлен без перезапуска, `dpkg --configure -a` перезапускает на проверенном наборе. **Порталы `basic`** (FR-59, FR-60): публикация — с логином и паролем своего портала, порталы разрешаются по `Host` и `clientId`; логин B с `clientId` A — `4036`, без учётных данных, без пароля и с чужим паролем — `4026`; отдельно у GET `/bitrix/pub/` проверены чужой пароль — `4026` и принятие верного пароля; логин B с `Host` A — публикация у B, у A её нет. **Порт `443`** (NFR-36, FR-63): `ip_unprivileged_port_start` контейнера (Docker ставит `0`) возвращён к умолчанию ядра — `1024`; без дроп-ина перезапуск отказывает, журнал называет дроп-ин `CAP_NET_BIND_SERVICE`; с дроп-ином из `site/content/docs/deployment/systemd.md` — старт, у процесса ровно это право; пара в `/etc/bsetup-pushd/tls/` (`0750` и `0640 root:bsetup-pushd`, временные имена и `mv`) — после `systemctl reload` новое рукопожатие с SNI и без получает новый серийный номер при прежнем `MainPID`, а long-polling по TLS с префиксом `/default/`, удержанный до замены, получает публикацию; хук certbot из с `RENEWED_LINEAGE` — ещё одна пара без перезапуска; дроп-ин, фрагмент и `tls/` затем снимаются. Битый файл — `reload` отказывает, прежний набор обслуживает; `BSPUSH_TENANT_DEFAULT_KEY` в созданном `/etc/default/bsetup-pushd` — подписывает новый ключ, прежний получает `4010`. **Апгрейды без tty** — на пакетах, пересобранных из нового с другой версией: нетронутый conffile, изменённый пакетом, заменяется молча; conffile, правленный администратором и изменённый пакетом, — вопрос dpkg без флагов, `--force-confold` правку сохраняет; конфигурацию отвергает новый бинарь (переменная в `/etc/default`) — dpkg отказывает, пакет `iF`, работает прежний процесс, `dpkg --configure -a` после правки перезапускает; перезапуск отказывает (`Environment=` дроп-ина, которого проверка не видит) — отказ dpkg и метка перезапуска, `--configure -a` сразу после правки поднимает сервис; `policy-rc.d` с кодом 101 — апгрейд проходит без перезапуска, вывод велит `systemctl restart`; отключённый администратором юнит остаётся отключённым. **Удаление** маскирует юнит, повторная установка запускает сервис; **purge** снимает `/etc/bsetup-pushd` и состояние юнита, а `/etc/default/bsetup-pushd` и файлы администратора в `/etc/bsetup-pushd/tls/` оставляет; установка поверх оставшейся группы |
| `make lint/deb` | lintian `--pedantic` по четырём пакетам `VERSION`: замечание сверх подавленных — отказ |
| `make test/image` | `test/acceptance/image.sh`: версия, метки, пользователь `65532`, `STOPSIGNAL`, лицензии, пустой `conf.d` и портал `default` без ключа; без ключа контейнер не стартует, и отказ называет `tenants.d/default.toml` и обе переменные ключа; смонтированный конфиг образ не трогает; `BSPUSH_TENANT_DEFAULT_KEY_FILE` из смонтированного каталога секрета — старт и подпись, `docker kill -s HUP` перечитывает файл ключа без перезапуска — новый ключ подписывает, прежний получает `4010`; `BSPUSH_TENANTS_SOURCE=sql` с таблицей SQLite — старт без ключа файла и подпись ключом строки; оба арендатора смонтированного `cluster.toml` объявляют `publish_auth`; слушатель TLS 8443 с парой каталогом — `docker kill -s HUP` меняет серийный номер, который рукопожатие видит с хоста, без перезапуска; `basic` с `BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE` — публикация с паролем доходит до подписки по TLS, без пароля и с чужим — `4026`; облачный процесс (`BSPUSH_SERVER_CLOUD_MODE=true`, `client_id` — хеш лицензии) — подписанная публикация `/default/pub/` — `200` и доставка подписке `/default/subws/` с `clientId`, неподписанная и с чужой подписью — `4026`; с `BSPUSH_TENANT_DEFAULT_KEY` — пробы, публикация снаружи, подпись, мягкая остановка |
| `make test/acceptance` | стенд bitrix-env (`test/acceptance/stand/`, раздел Б `test/acceptance/CHECKLIST.md`): пакет по [замена в bitrix-env](../../site/content/docs/deployment/migration.md), nginx роли, векторы оригинала, обходы, формы хита PHP; клиенты pull.js под трафиком — `systemctl reload` без единого обрыва подписки и с доставкой в окне перечитывания, мягкая остановка и апгрейд пакета без потерь (на стенде) |
| `make test/nginx` | nginx [nginx](../../site/content/docs/deployment/nginx.md) и конфиг роли bitrix-env перед раскладкой пакета — у bitrix-env с фрагментом `conf.d/bitrix-env.toml`: `nginx -t`, граница доверия, обходы, клиенты; портал `basic` — публикация на 8895 с логином и паролем — `200`, без них и с чужим паролем — `4026`, с неизвестным логином — `4036`, тело сверх `max_payload` — `413` и без пароля; nginx без `Host` дописывает префикс `/default/` в `proxy_pass` — подписка и апгрейд доходят до арендатора префикса (ADR-0078) |
| `make test/compose` | оба файла compose [Docker](../../site/content/docs/deployment/docker.md): `config`, отказ без ключа, `up`, пробы, публикация и доставка докачкой и живьём |

## Выпуск по тегу

`make release` (`scripts/release.sh`) запускается на теге `vX.Y.Z[-пре]` и чистом дереве:

```bash
git tag -a v1.0.0-rc.1 -m v1.0.0-rc.1
make release                          # dist/release/1.0.0-rc.1/: бинари, 4 .deb, SBOM,
                                      # THIRD_PARTY_LICENSES, архив OCI, SHA256SUMS
git tag -a v1.0.0 -m v1.0.0           # приёмка без правок — тот же коммит
RELEASE_TAG=v1.0.0 make release       # тегов версии на HEAD два — тег называется явно
```

Тег — semver без метаданных сборки, пререлиз — с буквы (`-rc.1`, `-beta.2`): пререлиз с цифры
(`v1.0.0-1`) дал бы версию dpkg старше выпуска, и скрипт его отвергает. Без тега на HEAD, с двумя
тегами версии без `RELEASE_TAG`, с `RELEASE_TAG` не на HEAD и на грязном дереве — отказ до сборки.
Скрипт собирает `build/linux`, `package/deb`, `sbom` и `package/oci` с `VERSION` тега,
`SOURCE_DATE_EPOCH` коммита и образом без кеша сборки (слой из кеша несёт mtime той сборки, что
его положила), складывает набор в `dist/release/<версия>/` с именами без «`~`» и проверяет его:
`version` бинаря этой архитектуры, версию dpkg и бинарь каждого пакета, ровно платформы
`linux/amd64` и `linux/arm64` образа, у каждой — метку версии, ревизию коммита тега и бинарь
выпуска (`scripts/oci inspect`). Любой отказ проверки — выпуск без `SHA256SUMS` и код выхода не
ноль; упавшая команда называет свою строку. Двойная сборка одного тега даёт одинаковый
`SHA256SUMS` ([ADR-0047](../adr/0047-release-from-tag.md)). `THIRD_PARTY_LICENSES` в выпуск идёт из
репозитория: его полноту держит `make audit`, а пересобирает `make licenses`. Самопроверку держат
тесты `build/package/release_flow_test.go` на подменных `make`, `go` и `docker`.

**SBOM и лицензии.** SBOM выпуска (`make sbom`) воспроизводим вне машины сборки: `cyclonedx-gomod`
пишет в `metadata.tools` хеши собственного бинаря, а тот собирается `go install` под ОС сборщика с
путями его кеша модулей, поэтому цель после генерации убирает их (`scripts/sbom normalize`), не
трогая больше ни байта; самопроверка выпуска сверяет версию основного компонента SBOM с тегом и его
платформу (`scripts/sbom inspect`). Держит это `make test/sbom` — два прогона с разными
`GOMODCACHE` ([ADR-0047](../adr/0047-release-from-tag.md), поправка). Лицензий в SBOM нет: генератор
определяет их эвристически и у трёх модулей ошибался, а основному компоненту приписывал Apache-2.0
вместо MIT. **Авторитетный перечень лицензий выпуска — `THIRD_PARTY_LICENSES`**: его собирает `make
licenses`, полноту против `go list -deps` обеих платформ держит
`build/package.TestThirdPartyLicensesCoverEveryModuleOfTheBuild`, и он лежит в выпуске, пакете и
образе.

Выпуск собирается в обычном клоне, а не в связанном рабочем дереве `git worktree`: SBOM пишет
`cyclonedx-gomod`, который читает репозиторий сам (go-git) и в рабочем дереве с `.git`-файлом вместо
каталога отказывает «failed to determine version of main module: git: object not found» — уже после
бинарей и пакетов. Поэтому `scripts/release.sh` сравнивает `git rev-parse --git-dir` с
`--git-common-dir` и в связанном рабочем дереве отказывает до сборки
(`build/package.TestReleaseRefusesLinkedWorktree`). Архив OCI выпуска `make scan/oci` сканирует из
каталога, расшаренного с Docker: trivy монтирует кеш и макет, а временный каталог macOS в
виртуальную машину Docker не проброшен.

**Выкладка** — `git push` на GitHub: пушится ветка, а затем один тег — явным именем; тег запускает
`release.yml`:

```bash
git push origin main
git push origin v1.0.0
```

Не `git push --tags` и не `--follow-tags`: GitHub не создаёт событий push, если одним push пришло
больше трёх тегов, и `release.yml` не запустился бы вовсе, а при трёх и меньше каждый пришедший тег
запустил бы свой выпуск. Теги кандидатов `vX.Y.Z-rc.*` остаются локальными и не пушатся: каждый
запустил бы `release.yml` — pre-release на GitHub и образ в ghcr.io — со своей редакцией workflow, а
кандидат — внутренняя приёмка, его набор собирается локально (`test/acceptance/CHECKLIST.md`, раздел
Д).

Предварительные условия в организации GitHub `bsetup` — их не проверить локально, и первый выпуск
упадёт на них, а не на коде:

- **права `GITHUB_TOKEN`.** Job `release` просит `contents: write` и `packages: write`; если
  организация ограничила права workflow (Settings → Actions → General → Workflow permissions) ниже
  запрошенных, `gh release create` и `skopeo copy` отказывают `403`;
- **создание пакетов из Actions.** Первую выкладку `ghcr.io/bsetup/push` делает `GITHUB_TOKEN`
  workflow, и пакет создаётся, только если политика организации (Settings → Packages, «Package
  creation») разрешает участникам создавать пакеты нужной видимости;
- **видимость пакета.** Новый пакет организации создаётся с видимостью по умолчанию — обычно
  приватным, — и `docker pull ghcr.io/bsetup/push:<версия>` без входа отвечает `unauthorized`, пока
  видимость не переключена на `public` в настройках пакета. Связь пакета с репозиторием даёт метка
  `org.opencontainers.image.source` образа; права репозитория на пакет — в «Manage Actions access»
  пакета, если организация их не наследует.

Порядок шагов `release.yml` построен так, чтобы упавший job не оставлял опубликованного неполного
выпуска; перезапуск job'а идемпотентен.
