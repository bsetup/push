# Развёртывание и интеграция

Указатель для ссылок из принятых ADR. Начните с
[руководства по развёртыванию](deployment/README.md).

## 1. Три сценария развёртывания

[выбор сценария](deployment/README.md).

### 1.1. Standalone на одной машине

[установка standalone](deployment/standalone.md).

### 1.2. Один инстанс с внешней инфраструктурой

[установка single](deployment/single.md).

### 1.3. Кластер

[кластер](deployment/cluster.md) · [оценка нагрузки и замеры](deployment/capacity.md).

### 1.4. Порядок величин пропускной способности

[оценка нагрузки и замеры](deployment/capacity.md).

## 2. Установка бинаря и systemd-юнит

[пакет Debian](deployment/debian.md) · [управление systemd](deployment/systemd.md) ·
[установка без пакета](deployment/binary.md).

### 2.1. Раскладка путей

[пакет Debian](deployment/debian.md).

### 2.2. Конфигурация

[пакет Debian](deployment/debian.md).

### 2.3. systemd-юнит

[управление systemd](deployment/systemd.md) · [оценка нагрузки и замеры](deployment/capacity.md) ·
[установка без пакета](deployment/binary.md).

### 2.4. СУБД и Redis: права, версии, соединения

[PostgreSQL и MySQL](deployment/sql.md) · [эксплуатация Redis](deployment/redis.md).

## 3. Docker

[Docker](deployment/docker.md).

## 4. Пакеты DEB для Debian 12 и 13

[пакет Debian](deployment/debian.md).

### 4.1. Сборка пакетов

[сборка пакетов](development/release.md).

### 4.2. Апгрейд, conffile и lintian

[обновление и откат](deployment/upgrade.md).

## 5. Интеграция с nginx

[настройка nginx](deployment/nginx.md).

## 6. Интеграция с PHP-модулем pull

[подключение портала](deployment/portal.md).

## 7. Замена работающего оригинала

[переход с bitrix-env](deployment/migration.md).

## 8. Эксплуатация

[метрики и журналы](deployment/monitoring.md) · [диагностика CLI](deployment/cli.md).

### 8.1. Метрики

[метрики](deployment/monitoring.md#метрики).

### 8.2. Логи

[логи](deployment/monitoring.md#журналы).

### 8.3. `inspect`

[команда inspect](deployment/cli.md#inspect).

### 8.4. `config`

[проверка конфигурации](deployment/cli.md#проверка-конфигурации).

## 9. Обновление между версиями

[обновление и откат](deployment/upgrade.md).

## 10. Типовые неисправности

[диагностика неисправностей](deployment/troubleshooting.md).

## 11. Известные ограничения

[известные ограничения](deployment/limitations.md).

## 12. Сценарии эксплуатации

[выбор сценария](deployment/README.md).

### 12.1. Режим процесса: обычный или облачный

[выбор сценария](deployment/README.md).

### 12.2. Публикация: Basic, подпись и отказ, которого не видит портал

[несколько порталов](deployment/multitenancy.md) ·
[отказы публикации](deployment/monitoring.md#отказы-публикации).

### 12.3. Сценарий 1: одна машина, один портал

[подключение портала](deployment/portal.md) · [переход с bitrix-env](deployment/migration.md).

### 12.4. Сценарий 2: изолированные порталы на одной машине

[несколько порталов](deployment/multitenancy.md).

### 12.5. Сценарий 2б: nginx не передаёт `Host`

[префикс без Host](deployment/multitenancy.md#если-nginx-не-передаёт-host).

### 12.6. Сценарий 3: push на отдельной машине, браузеры напрямую

[прямой TLS](deployment/direct-tls.md).

### 12.7. Сценарий 4: push на отдельной машине, облачный режим

[облачный режим](deployment/cloud-mode.md) ·
[проверка сертификата в PHP](deployment/direct-tls.md#проверка-сертификата-в-php).

### 12.8. Сценарий 5: кластер за балансировщиком

[кластер](deployment/cluster.md).

### 12.9. Сценарий 6: Docker рядом с порталом

[подключение портала в Docker](deployment/docker.md#подключение-портала).
