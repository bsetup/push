+++
title = 'Настройки модуля pull'
+++

# Настройки модуля pull

Модуль `pull` настраивается на инсталляцию Bitrix: `pull.value.*` в `.settings.php` портала и
опции, сохранённые формой настроек в его базе. Один процесс `bsetup-pushd` обслуживает
несколько порталов, и каждому соответствует свой `[[tenant]]`: ключ портала (`signature_key`)
переносится в `[[tenant]].key` (или `key_file`), алгоритм — в `[[tenant]].algo`. Ключ и
алгоритм обязаны совпадать. Когда арендаторов несколько, браузер выбирает портал по `Host`
или префиксу `/<id>/` в адресах `path_to_*`. Импорта конфигурации оригинала нет.

Опции, сохранённые формой настроек (они лежат в базе портала), сильнее `pull.value.*` в
`.settings.php`: правку файла, которая не действует, ищут сначала там (pull 26.100,
`pull/classes/general/pull_options.php:568-588`). Облачный режим настраивается только опциями
в базе (ниже).

## Обычный режим

Порядок подключения — в [сценарии для одного портала](../deployment/portal.md).

`path_to_*` портала — полный URL со схемой, хостом и путём; `paths.*` сервера — только путь,
хост и схему даёт nginx или адрес слушателя. У однопортальной установки арендатор `default`:
`key` в `tenants.d/default.toml` или переменная `BSPUSH_TENANT_DEFAULT_KEY` (`…_KEY_FILE` —
путь к файлу с ключом).

| Настройка pull | Настройка сервера | Примечание |
|---|---|---|
| `signature_key` | `[[tenant]].key` или `key_file` | тот же секрет, байты строки как есть, без hex-декодирования |
| `signature_algo` | `[[tenant]].algo` или `security.algo` | умолчания совпадают: `sha1` |
| `path_to_listener` | `paths.sub` и `[[listener]]` с маршрутом `sub` | в `.settings.php` — полный URL; `paths.*` — только путь |
| `path_to_websocket` и `path_to_websocket_secure` | `paths.subws` и тот же слушатель с `sub` | один маршрут `sub` обслуживает оба пути; `_secure` отличается только схемой, TLS задаёт `listener[].tls` |
| `path_to_publish` | `paths.pub` и слушатель с `pub`; `[[tenant]].publish_auth`, `publish_secret_file` | доверенный маршрут публикации; `?clientId=<client_id>` называет арендатора, но права публиковать не даёт |
| `path_to_publish_web` и `path_to_publish_web_secure` | `paths.rest` и слушатель с `rest` | REST-маршрут, обращённый к браузеру, недоверенный |
| `path_to_mobile_listener` и `path_to_mobile_listener_secure` | `paths.sub` и порты 8893/8894 nginx | отдельного маршрута нет: за этими портами — те же пути подписки ([настройка nginx][nginx]). Модуль не отдаёт адрес клиенту, его читает только проверка сайта; уведомления на телефон идут через облачный сервис Bitrix |
| любой `path_to_*` с префиксом `/<id>/` | `[[tenant]].id` | сервер срезает первый сегмент пути, если он равен `id`, и называет им арендатора на всех маршрутах в обоих режимах. Нужен прямой доступ или nginx со своим `location /<id>/…`: `location /bitrix/…` роли bitrix-env префикс не пропустит |
| `nginx_version` | — отдельного ключа нет | это версия протокола модуля `pull` (`'4'`), а не версия nginx |
| `nginx` | — соответствия нет | флаг «Bitrix управляет конфигом nginx»; в топологии bitrix-env с `proxy_pass` на порты 8010–9011 не используется |

Basic в `path_to_publish`: логин `userinfo` — `id` арендатора, пароль — `publish_secret`;
PHP-клиент Битрикса шлёт `Authorization: Basic` сам
([диагностика отказа публикации][pub]). `publish_auth` объявлен у арендатора:
`network` защищает сеть, `basic` проверяет секрет.

## Пределы публикации

`nginx_command_per_hit` — ключ `.settings.php`; три `limit_max_*` — настройки модуля `pull` в
базе портала (`COption`, умолчания — `pull/default_option.php`), а не ключи файла.

| Настройка pull | Предел сервера | Примечание |
|---|---|---|
| `nginx_command_per_hit` (умолчание 100) | `limits.max_channels_per_request` | сколько каналов PHP кладёт в `CHANNEL_ID` одного текстового `POST /pub/`; больше предела — `4018` |
| `limit_max_channels_per_request` (умолчание 100) | `limits.max_channels_per_request` | получателей на одно сообщение protobuf; больше предела — `4018` |
| `limit_max_messages_per_request` (умолчание 100) | `limits.max_messages_per_request` | сообщений в одном `Request` — все события хита разом; больше предела — `4016` |
| `limit_max_payload` (умолчание 1048576) | `limits.max_payload` | PHP режет батч по `limit_max_payload − 200` байт; тело больше `max_payload` — `413` |

Пределы сервера обязаны быть не меньше настроек портала, иначе публикация теряется, а PHP об
этом не узнаёт. Текстовый хит получает `200` ещё до проверки, батч protobuf проверяется до
подтверждения и получает `400` с телом «`4016: …`» или «`4018: …`», но PHP код ответа не читает
ни в одном из случаев. Отказ видит эксплуатант: запись уровня `warn` «публикация доверенного
маршрута отвергнута» с кодом, арендатором и источником и счётчик
`bsetup_push_publish_rejected_total{tenant,code}`. Диагностика —
[метрики и журналы][metrics].

## Облачный режим

На сервере `server.cloud_mode = true` — ключ TOML. На стороне Bitrix режим `shared`
задают опциями модуля `pull` в базе портала, не в `.settings.php`. Соответствия и имена
методов ниже — для `pull` 26.100. Порядок действий — в
[сценарии подключения облачного портала][cloud].

| Опция модуля pull | Метод | Ключ bsetup-pushd | Примечание |
|---|---|---|---|
| `server_mode` | `CPullOptions::SetQueueServerMode(CPullOptions::SERVER_MODE_SHARED)` | `server.cloud_mode = true` | режим один на процесс; смена — перезапуск |
| `shared_server_address` | `SharedServer\Config::setServerAddress('push.example.ru/portal-a')` | адрес слушателя и `[[tenant]].id` | `хост[:порт]/<id>` без схемы, завершающего `/`, `?` и `#`: модуль склеивает адреса строкой (`pull/lib/sharedserver/config.php:60-102`) |
| `shared_server_key` | `SharedServer\Config::setSignatureKey('<ключ>')` | `[[tenant]].key` или `key_file` | не короче 32 байт и свой у каждого арендатора; подписывает каналы и публикацию |
| `signature_algo` | `Option::set('pull', 'signature_algo', 'sha256')` | `[[tenant]].algo` | значение из `sha1` … `sha512`, равное `algo` арендатора: схемы №4 и №5 подписи публикации — тем же алгоритмом |
| `registered_on_shared_server` | `SharedServer\Config::setRegistered(true)` | — | признак «зарегистрирован»; без него форма настроек пытается зарегистрироваться на `/register-client/`, которого нет |
| `clientId` портала | `SharedServer\Client::getPublicLicenseCode()` — `md5('BITRIX' . ключ лицензии . 'LICENCE')` | `[[tenant]].client_id` | обязателен, 32 знака `0-9a-f`; хеш DEMO `9300e3d70f5eb313b91e90b11fe0bdea` отвергается |

[nginx]: ../deployment/nginx.md#собрать-конфигурацию
[pub]: ../deployment/monitoring.md#отказы-публикации
[metrics]: ../deployment/monitoring.md#метрики
[cloud]: ../deployment/cloud-mode.md
