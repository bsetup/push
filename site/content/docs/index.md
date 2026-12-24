---
title: bsetup-push – сервер доставки сообщений для 1С-Битрикс
layout: landing
description: >-
  Установка и настройка push-сервера для 1С-Битрикс, переход с bx-push-server
  и проверка доставки сообщений.
---

# bsetup-push {anchor=false}

— сервер доставки сообщений для коробочного 1С-Битрикс с классическим модулем `pull`,
замена `bx-push-server` 3.1.0 в пределах [контракта протокола](compatibility/README.md).
Без внешних сервисов история хранится в SQLite, остальные данные — в памяти процесса.

{{< button href="/docs/deployment/debian" >}}Установить на Debian{{< /button >}}

{{< landing-columns >}}
- ## Другие способы запуска {anchor=false}
  [Docker и Compose](deployment/docker.md) и другие
  [варианты развёртывания](deployment/README.md).

- ## Перейти с bx-push-server {anchor=false}
  [Процедура перехода и отката](deployment/migration.md) и
  [отличия и ограничения](differences/README.md). История старого сервера не переносится.

- ## Разобрать сбой {anchor=false}
  [Диагностика по симптомам](deployment/troubleshooting.md).
{{< /landing-columns >}}

## Справочники

- [Конфигурация](configuration/README.md) и [настройки pull](configuration/bitrix.md).
- [Протокол](compatibility/README.md) и [архитектура](architecture/README.md).

[Разработка на GitHub](https://github.com/bsetup/push#разработка).
