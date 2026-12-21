# Чистая установка пакета на Debian

Этот порядок — для хоста без работающего push-сервера. Если меняете Node.js в bitrix-env,
начните с [сохранения ключа и переключения](migration.md), а не с установки поверх него.

1. На Debian 13 выберите `trixie`. Архитектуру пакета покажет
   `dpkg --print-architecture`: `amd64` или `arm64` для поставляемых пакетов.
2. Проверьте `sudo ss -ltn '( sport = :8010 or sport = :9010 )'`: строк со слушателями
   этих портов быть не должно. Если их занял bitrix-env, используйте сценарий замены выше;
   если другой сервис, сначала освободите порты.
3. [Скачайте и сверьте пакет](release.md#скачать-и-сверить-файл) для `trixie` и своей
   архитектуры. Если выпуска нет, [соберите пакет](../development/release.md#сборка-пакетов)
   локально и перенесите его на этот хост. Перейдите в каталог с выбранным файлом.
4. В той же оболочке переменная `artifact` уже содержит имя проверенного файла выпуска. Для
   локальной сборки задайте её фактическим именем выбранного файла: оно содержит ревизию Debian
   `-1~trixie1` и отличается от имени файла выпуска. Для локального файла задайте, подставив имя:

   ```bash
   artifact='<имя-локального-файла>.deb'
   ```

   Для скачанного выпуска оставьте `artifact` после проверки суммы без изменения. В обоих
   случаях установите выбранный файл:

   ```bash
   sudo dpkg -i "./$artifact"
   ```

5. При чистой установке без файлов `tenants.d/*.toml` пакет создаёт `default.toml` со случайным
   ключом из 32 байт. При работающем systemd сервис включается и запускается, если политика
   `policy-rc.d` этого не запрещает. Проверьте `systemctl is-active bsetup-pushd` и
   `curl -fsS http://127.0.0.1:9090/readyz`: `active` и HTTP 200 означают, что процесс запущен
   и хранилище отвечает. Проверка доставки — после подключения портала.

Если запуск пропущен политикой или systemd недоступен, установка сообщает об этом; запустите
`sudo systemctl start bsetup-pushd` на работающем systemd. Если запуск отказал, причина в
`journalctl -u bsetup-pushd`; после устранения выполните `sudo dpkg --configure -a`.
Для обновления уже установленной версии см. [обновление пакета](upgrade.md).

## Состав пакета

| Файл в пакете | Путь | Роль |
|---|---|---|
| бинарь | `/usr/bin/bsetup-pushd` | сам сервер, статический |
| юнит | `/usr/lib/systemd/system/bsetup-pushd.service` | [файл юнита и жизненный цикл](systemd.md) |
| conffile | `/etc/bsetup-pushd/config.toml` | основной файл, который не правят: `include` фрагментов `conf.d`, пара слушателей на loopback, доверенный nginx, `[tenants] include` порталов `tenants.d`, путь к базе SQLite; остальное — умолчания режима `standalone`; нетронутый апгрейд заменяет молча |
| conffile | `/etc/logrotate.d/bsetup-pushd` | только для файлового sink |
| пресеты | `/usr/share/bsetup-pushd/examples/*.toml` | справочные копии пресетов репозитория, кроме `dev.toml` |
| образцы фрагментов | `/usr/share/bsetup-pushd/examples/conf.d/*.toml` | `bitrix-env.toml` — восемь слушателей оригинала (FR-46); копируется в `/etc/bsetup-pushd/conf.d/` ([переход с bitrix-env](migration.md)) |
| образцы порталов | `/usr/share/bsetup-pushd/examples/tenants.d/*.toml` | `example.toml` — портал без ключа; копируется в `/etc/bsetup-pushd/tenants.d/` |
| подавления lintian | `/usr/share/lintian/overrides/bsetup-pushd` | сознательные замечания `lintian` с причиной у каждого |
| лицензия | `/usr/share/doc/bsetup-pushd/copyright` | DEP-5: исходники bsetup-pushd — MIT, текст — дословная копия `LICENSE`; отсылка к лицензиям вкомпилированных модулей |
| сторонние лицензии | `/usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES` | тексты лицензий и уведомлений (NOTICE) стандартной библиотеки Go и каждого вкомпилированного модуля, для MPL-2.0 — ссылка на исходный код версии (`make licenses`) |
| changelog | `/usr/share/doc/bsetup-pushd/changelog.Debian.gz` | версия и дистрибутив пакета |

`Depends:` только `passwd` — из него `postinst` берёт `useradd`, — и больше ничего. Пакета `adduser`
в зависимостях нет намеренно: в базовой установке Debian 13 его нет вовсе, и `dpkg -i` на чистой
системе без сети отказал бы разрешением зависимости; у `passwd` `Priority: required`, он есть в
обоих дистрибутивах. Бинарь собран с `CGO_ENABLED=0`: ни `libsqlite3`, ни клиентских библиотек СУБД,
ни какого-либо динамического рантайма, кроме ядра ОС.

## Файлы, которые создаются при установке и работе

| Путь | Назначение | Владелец | Права |
|---|---|---|---|
| `/usr/bin/bsetup-pushd` | статический бинарь | `root:root` | `0755` |
| `/etc/bsetup-pushd/config.toml` | основной файл — conffile пакета, который не правят: фрагменты `conf.d`, порталы `tenants.d`, пара слушателей, путь к базе | `root:bsetup-pushd` | `0640` |
| `/etc/bsetup-pushd/conf.d/` | фрагменты `*.toml` администратора — переопределения общих настроек | `root:bsetup-pushd` | `2750` |
| `/etc/bsetup-pushd/tenants.d/` | файлы порталов `*.toml` — только `[[tenant]]` с ключами подписи | `root:bsetup-pushd` | `2750` |
| `/etc/bsetup-pushd/tenants.d/default.toml` | портал `default` со случайным ключом — его создаёт установка пакета | `root:bsetup-pushd` | `0640` |
| `/etc/bsetup-pushd/tls/` | пара TLS слушателя (`fullchain.pem`, `privkey.pem`); каталога в пакете нет — его заводит администратор или [хук certbot](systemd.md#пара-tls); [`purge`](upgrade.md#удаление-и-повторная-установка) его не трогает | `root:bsetup-pushd`, файлы — так же | `0750`, файлы `0640` |
| `/usr/share/bsetup-pushd/examples/` | пресеты (`standalone.toml`, `single.toml`, `cluster.toml`) и образцы `conf.d/bitrix-env.toml` и `tenants.d/example.toml` для копирования; конфигурация разработки `dev.toml` с общеизвестным ключом в поставку не входит | `root:root` | `0755`, файлы `0644` |
| `/var/lib/bsetup-pushd/store.db` | файл sqlite (режимы с `store.driver = "sqlite"`); таблица арендаторов `tenants` — там же, если `tenants.dsn` указывает на этот файл | `bsetup-pushd:bsetup-pushd` | `0640` |
| `/var/lib/bsetup-pushd/store.db.<компонент>-v<версия>-<время>.bak` | копия базы, снятая перед миграцией схемы ([ADR-0072](../adr/0072-sqlite-copy-before-migration.md)); лежит, пока её не удалит администратор ([резервная копия и откат](upgrade.md)) | `bsetup-pushd:bsetup-pushd` | не шире `store.db` |
| `/var/log/bsetup-pushd/` | файловые логи, только если явно включён файловый sink | `bsetup-pushd:bsetup-pushd` | `0750` |

Системный пользователь и группа называются `bsetup-pushd`.
Конфигурация принадлежит `root` и открыта на чтение только группе сервиса: в `tenants.d` — ключи
подписи порталов, во фрагментах `conf.d` бывают пароли строк подключения. Владельца и права
проставляет `postinst`, а не архив пакета — дерево `.deb` распаковывается от `root:root`, когда
группы ещё нет. Каталоги `conf.d` и `tenants.d` — `2750`: бит setgid отдаёт группе сервиса файл,
который в них создаёт `root`, и сервис его читает, а `0750` закрывает их содержимое от остальных
пользователей машины ([ADR-0073](../adr/0073-package-generates-default-tenant-and-starts.md)).

Переменные `BSPUSH_*` юнит читает из `/etc/default/bsetup-pushd` (`EnvironmentFile=-`): файл
необязателен, пакет его не ставит — его заводит администратор, если переменные ему нужны, с
правами `0640 root:root`.

## Где править настройки

Не правьте [основной conffile](../../build/package/config/config.toml): изменения настроек пишите
в `conf.d/*.toml`, порталы — в `tenants.d/*.toml`, переменные — в `/etc/default/bsetup-pushd`.
[Правила чтения файлов](../configuration/README.md#файлы-конфигурации) и
[проверка конфигурации пакета](cli.md#проверка-конфигурации) одинаковы для обоих вариантов
установки. Список поставляемых образцов находится в `/usr/share/bsetup-pushd/examples/`.

По умолчанию журнал — в journald. [Настройка logrotate](../../build/package/logrotate/bsetup-pushd)
действует только на файловый журнал. Она использует `copytruncate`, а не `SIGHUP`: сигнал
перечитывает конфигурацию, но не переоткрывает файл журнала.

Подписка слушает `127.0.0.1:8010`, `pub` и `rest` — `127.0.0.1:9010`. IPv4 loopback уже
внесён в доверенные прокси. Служебный адрес `127.0.0.1:9090` отдельный и не нужен в публичном
nginx. Пакет не заводит дополнительные порты роли bitrix-env: [её фрагмент](migration.md) нужен
только при замене. Дальше выберите [SQLite](standalone.md) или [PostgreSQL и Redis](single.md).
