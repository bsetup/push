# bsetup-push

`bsetup-pushd` — сервер доставки сообщений для модуля `pull` Bitrix, замена
`bx-push-server` 3.1.0. PHP-модуль публикует сообщения по HTTP, браузер получает их через
WebSocket или long-polling. Сервер воспроизводит внешний протокол оригинала в пределах
[контракта совместимости](docs/compatibility/README.md); это не замена самого портала Bitrix.
Перед переходом изучите [отличия и ограничения](docs/differences/README.md): в частности,
история оригинального сервера не переносится.

## Установка и подключение портала

Для одного процесса на Debian 13 выберите хранилище и режим портала, затем выполните страницы
слева направо:

| Инфраструктура | Обычный портал | Облачный режим pull |
|---|---|---|
| SQLite на том же хосте | [Пакет](docs/deployment/debian.md) → [standalone](docs/deployment/standalone.md) → [портал](docs/deployment/portal.md) | [Пакет](docs/deployment/debian.md) → [standalone](docs/deployment/standalone.md) → [cloud](docs/deployment/cloud-mode.md) |
| PostgreSQL и Redis | [Пакет](docs/deployment/debian.md) → [single](docs/deployment/single.md) → [портал](docs/deployment/portal.md) | [Пакет](docs/deployment/debian.md) → [single](docs/deployment/single.md) → [cloud](docs/deployment/cloud-mode.md) |

Если заменяете работающий сервер в bitrix-env, начните со
[сценария миграции и возврата](docs/deployment/migration.md),
а не с чистой установки. Для отдельной лаборатории доступна
[демонстрация отказов в Docker Compose](docs/deployment/compose-ha.md): она работает на одном
хосте и не является готовой отказоустойчивой инфраструктурой.
Другие варианты и эксплуатационные процедуры — в [развёртывании](docs/deployment/README.md).

## Быстрый старт

[Локальная проверка доставки из исходников](docs/deployment/quickstart.md).

## Документация

- [Справочник конфигурации](docs/configuration/README.md) и
  [настройки модуля pull](docs/configuration/bitrix.md).
- [Архитектура](docs/architecture/README.md) и
  [руководство разработчика](docs/development/README.md).
- [Артефакты и проверка целостности](docs/deployment/release.md).

## Лицензия

[MIT](LICENSE).
