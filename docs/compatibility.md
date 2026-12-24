# Совместимость

Вход в [справочник протокола](../site/content/docs/compatibility/README.md). Ниже — адреса прежних
разделов договора.

## 1. Маршруты

[Открыть раздел](../site/content/docs/compatibility/routes.md#маршруты).

### 1.1. Таблица маршрутов

[Открыть раздел](../site/content/docs/compatibility/routes.md#таблица-маршрутов).

### 1.2. Сопоставление пути

[Открыть раздел](../site/content/docs/compatibility/routes.md#сопоставление-пути).

### 1.3. Маршруты, которых нет

[Открыть раздел](../site/content/docs/compatibility/routes.md#маршруты-которых-нет).

### 1.4. Семантика `/pub/`

[Открыть раздел](../site/content/docs/compatibility/routes.md#семантика-pub).

### 1.5. Семантика long-polling (`GET /sub/`)

[Открыть раздел](../site/content/docs/compatibility/routes.md#семантика-long-polling-get-sub).

### 1.6. Семантика `/rest/`

[Открыть раздел](../site/content/docs/compatibility/routes.md#семантика-rest).

## 2. Параметры запроса и заголовки

[Открыть раздел](../site/content/docs/compatibility/requests.md#параметры-запроса-и-заголовки).

### 2.1. Query-параметры

[Открыть раздел](../site/content/docs/compatibility/requests.md#query-параметры).

### 2.2. Заголовки запроса

[Открыть раздел](../site/content/docs/compatibility/requests.md#заголовки-запроса).

### 2.3. Заголовки ответа и CORS

[Открыть раздел](../site/content/docs/compatibility/requests.md#заголовки-ответа-и-cors).

## 3. `CHANNEL_ID` и подписи

[Открыть раздел](../site/content/docs/compatibility/requests.md#channel_id-и-подписи).

### 3.1. Грамматика

[Открыть раздел](../site/content/docs/compatibility/requests.md#грамматика).

### 3.2. Ключ и алгоритм

[Открыть раздел](../site/content/docs/compatibility/requests.md#ключ-и-алгоритм).

### 3.3. Пять подписываемых значений

[Открыть раздел](../site/content/docs/compatibility/requests.md#пять-подписываемых-значений).

### 3.4. Сравнение подписи

[Открыть раздел](../site/content/docs/compatibility/requests.md#сравнение-подписи).

### 3.5. Где какая проверка включена

[Открыть раздел](../site/content/docs/compatibility/requests.md#где-какая-проверка-включена).

## 4. Модель доверия и арендаторы

[Открыть раздел](../site/content/docs/compatibility/requests.md#модель-доверия-и-арендаторы).

### 4.1. Доверенность по маршруту

[Открыть раздел](../site/content/docs/compatibility/requests.md#доверенность-по-маршруту).

### 4.2. Что может недоверенный

[Открыть раздел](../site/content/docs/compatibility/requests.md#что-может-недоверенный).

### 4.3. Отправитель

[Открыть раздел](../site/content/docs/compatibility/requests.md#отправитель).

### 4.4. Арендатор запроса

[Открыть раздел](../site/content/docs/compatibility/requests.md#арендатор-запроса).

## 5. Коды ошибок

[Открыть раздел](../site/content/docs/compatibility/errors.md#коды-ошибок).

### 5.1. Отображение в HTTP и в код закрытия WS

[Открыть раздел][compat-http-ws].

[compat-http-ws]:
../site/content/docs/compatibility/errors.md#отображение-в-http-и-в-код-закрытия-ws

### 5.2. Таблица `4010`–`4036`

[Открыть раздел](../site/content/docs/compatibility/errors.md#таблица-40104036).

### 5.3. Код вне унаследованного диапазона

[Открыть раздел](../site/content/docs/compatibility/errors.md#код-вне-унаследованного-диапазона).

## 6. Легаси-текстовый формат

[Открыть раздел](../site/content/docs/compatibility/formats.md#легаси-текстовый-формат).

### 6.1. Шаблон

[Открыть раздел](../site/content/docs/compatibility/formats.md#шаблон).

### 6.2. Пример со стенда

[Открыть раздел](../site/content/docs/compatibility/formats.md#пример-со-стенда).

### 6.3. Ловушки

[Открыть раздел](../site/content/docs/compatibility/formats.md#ловушки).

## 7. Protobuf-схема

[Открыть раздел](../site/content/docs/compatibility/formats.md#protobuf-схема).

### 7.1. Правила кодирования

[Открыть раздел](../site/content/docs/compatibility/formats.md#правила-кодирования).

### 7.2. Сообщения и поля

[Открыть раздел](../site/content/docs/compatibility/formats.md#сообщения-и-поля).

### 7.3. Что не входит в контракт или не имеет потребителя

[Открыть раздел][compat-protobuf].

[compat-protobuf]:
../site/content/docs/compatibility/formats.md#что-не-входит-в-контракт-или-не-имеет-потребителя

## 8. WebSocket

[Открыть раздел](../site/content/docs/compatibility/websocket.md#websocket).

### 8.1. Параметры соединения

[Открыть раздел](../site/content/docs/compatibility/websocket.md#параметры-соединения).

### 8.2. Батчинг и коды закрытия

[Открыть раздел](../site/content/docs/compatibility/websocket.md#батчинг-и-коды-закрытия).

## 9. Лимиты по умолчанию

[Открыть раздел](../site/content/docs/compatibility/errors.md#лимиты-по-умолчанию).

### 9.1. Лимиты

[Открыть раздел](../site/content/docs/compatibility/errors.md#лимиты).

### 9.2. Формат `/server-stat/`

[Маршрут `/server-stat/` не реализован][compat-server-stat]
([ADR-0064](adr/0064-server-stat-not-implemented.md)).

[compat-server-stat]:
../site/content/docs/compatibility/routes.md#маршруты-которых-нет

## 10. Graceful shutdown на проводе (`SERVER_RESTART`)

[Открыть раздел][compat-shutdown].

[compat-shutdown]:
../site/content/docs/compatibility/websocket.md#graceful-shutdown-на-проводе-server_restart

## 11. Проверенное экспериментально

[Открыть раздел](../site/content/docs/compatibility/evidence.md#проверенное-экспериментально).

### 11.1. Подтверждено экспериментально

[Открыть раздел](../site/content/docs/compatibility/evidence.md#подтверждено-экспериментально).

### 11.2. Выведено только по коду — экспериментально не проверялось

[Открыть раздел][по-коду].

### 11.3. Собственное поведение `bsetup-pushd` — не имеет эталона для сверки

[Открыть раздел][поведение].

[поведение]:
../site/content/docs/compatibility/evidence.md#собственное-поведение-bsetup-pushd--не-имеет-эталона-для-сверки

## 12. Сводка отклонений от оригинала

[Открыть раздел][compat-deviations].

[compat-deviations]:
../site/content/docs/compatibility/deviations.md#сводка-отклонений-от-оригинала

[по-коду]:
../site/content/docs/compatibility/evidence.md#выведено-только-по-коду--экспериментально-не-проверялось
