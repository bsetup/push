# Развёртывание и интеграция

Указатель для ссылок из принятых ADR. Начните с
[руководства по развёртыванию](../site/content/docs/deployment/README.md).

## 1. Три сценария развёртывания

[выбор сценария](../site/content/docs/deployment/README.md).

### 1.1. Standalone на одной машине

[установка standalone](../site/content/docs/deployment/single.md#sqlite-без-внешних-сервисов).

### 1.2. Один инстанс с внешней инфраструктурой

[установка single](../site/content/docs/deployment/single.md#postgresql-и-redis).

### 1.3. Кластер

[кластер](../site/content/docs/deployment/cluster.md) ·
[оценка нагрузки и замеры](../site/content/docs/deployment/capacity.md).

### 1.4. Порядок величин пропускной способности

[оценка нагрузки и замеры](../site/content/docs/deployment/capacity.md).

## 2. Установка бинаря и systemd-юнит

[пакет Debian](../site/content/docs/deployment/debian.md) ·
[управление systemd](../site/content/docs/deployment/systemd.md).

### 2.1. Раскладка путей

[пакет Debian](../site/content/docs/deployment/debian.md).

### 2.2. Конфигурация

[пакет Debian](../site/content/docs/deployment/debian.md).

### 2.3. systemd-юнит

[управление systemd](../site/content/docs/deployment/systemd.md) ·
[оценка нагрузки и замеры](../site/content/docs/deployment/capacity.md).

### 2.4. СУБД и Redis: права, версии, соединения

[PostgreSQL и MySQL](../site/content/docs/deployment/sql.md) ·
[эксплуатация Redis](../site/content/docs/deployment/redis.md).

## 3. Docker

[Docker](../site/content/docs/deployment/docker.md).

## 4. Пакеты DEB для Debian 12 и 13

[пакет Debian](../site/content/docs/deployment/debian.md).

### 4.1. Сборка пакетов

[сборка пакетов](development/release.md).

### 4.2. Апгрейд, conffile и lintian

[обновление и откат](../site/content/docs/deployment/upgrade.md).

## 5. Интеграция с nginx

[настройка nginx](../site/content/docs/deployment/nginx.md).

## 6. Интеграция с PHP-модулем pull

[подключение портала](../site/content/docs/deployment/portal.md).

## 7. Замена работающего оригинала

[переход с bitrix-env](../site/content/docs/deployment/migration.md).

## 8. Эксплуатация

[метрики и журналы](../site/content/docs/deployment/monitoring.md) ·
[диагностика CLI](../site/content/docs/deployment/cli.md).

### 8.1. Метрики

[метрики](../site/content/docs/deployment/monitoring.md#метрики).

### 8.2. Логи

[логи](../site/content/docs/deployment/monitoring.md#журналы).

### 8.3. `inspect`

[команда inspect](../site/content/docs/deployment/cli.md#inspect).

### 8.4. `config`

[проверка конфигурации](../site/content/docs/deployment/cli.md#проверка-конфигурации).

## 9. Обновление между версиями

[обновление и откат](../site/content/docs/deployment/upgrade.md).

## 10. Типовые неисправности

[диагностика неисправностей](../site/content/docs/deployment/troubleshooting.md).

## 11. Известные ограничения

[известные ограничения](../site/content/docs/deployment/limitations.md).

## 12. Сценарии эксплуатации

[выбор сценария](../site/content/docs/deployment/README.md).

### 12.1. Режим процесса: обычный или облачный

[выбор сценария](../site/content/docs/deployment/README.md).

### 12.2. Публикация: Basic, подпись и отказ, которого не видит портал

[несколько порталов](../site/content/docs/deployment/multitenancy.md) ·
[отказы публикации](../site/content/docs/deployment/monitoring.md#отказы-публикации).

### 12.3. Сценарий 1: одна машина, один портал

[подключение портала](../site/content/docs/deployment/portal.md) ·
[переход с bitrix-env](../site/content/docs/deployment/migration.md).

### 12.4. Сценарий 2: изолированные порталы на одной машине

[несколько порталов](../site/content/docs/deployment/multitenancy.md).

### 12.5. Сценарий 2б: nginx не передаёт `Host`

[префикс без Host](../site/content/docs/deployment/multitenancy.md#если-nginx-не-передаёт-host).

### 12.6. Сценарий 3: push на отдельной машине, браузеры напрямую

[прямой TLS](../site/content/docs/deployment/direct-tls.md).

### 12.7. Сценарий 4: push на отдельной машине, облачный режим

[облачный режим](../site/content/docs/deployment/cloud-mode.md) ·
[проверка сертификата в PHP][deploy-php-cert].

[deploy-php-cert]:
../site/content/docs/deployment/direct-tls.md#проверка-сертификата-в-php

### 12.8. Сценарий 5: кластер за балансировщиком

[кластер](../site/content/docs/deployment/cluster.md).

### 12.9. Сценарий 6: Docker рядом с порталом

[подключение портала в Docker](../site/content/docs/deployment/docker.md#подключение-портала).
