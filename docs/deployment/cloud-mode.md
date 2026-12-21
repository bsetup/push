# Облачный режим модуля pull

Облачная настройка дополняет [standalone](standalone.md) или [single](single.md): драйверы остаются
прежними, меняются публичный слушатель и арендаторы. Стороннее облако и регистрация не нужны
([ADR-0076](../adr/0076-pull-shared-mode-without-registration.md)). Для DEMO нужен обычный режим.
До переключения сохраните прежние файлы конфигурации, ключи и опции портала в защищённом месте
вне рабочих шаблонов. Если мигрируете с Node.js, используйте сначала
[сценарий замены и отката](migration.md): историю Node сервер не импортирует, общий Redis или
кластер с Node не поддерживается.

Выделите `push.example.test` отдельный IP: его порт 443 не должен быть занят nginx портала.
Подготовьте [пару TLS](systemd.md#пара-tls) и [дроп-ин порта](systemd.md#порты-ниже-1024);
после создания дроп-ина выполните `sudo systemctl daemon-reload`, а перезапуск оставьте до проверки
всех файлов ниже. До переключения установите и
[проверьте обработчик TLS в PHP](direct-tls.md#проверка-сертификата-в-php).
Если проверка невозможна или не проходит, ограничьте доступ PHP к серверу изолированной сетью
или VPN, как описано там. Сертификат должен соответствовать DNS-имени и быть доверен PHP.
Фрагмент `/etc/bsetup-pushd/conf.d/50-cloud.toml` заменяет массив слушателей целиком. Замените
учебный адрес `192.0.2.20` своим выделенным адресом; служебный слушатель остаётся на loopback.

```toml
# conf.d/50-cloud.toml — облачный режим: пути от корня, подписка, публикация и rest на 443
[server]
cloud_mode = true

[[listener]]
address = "192.0.2.20:443"
routes  = ["sub", "pub", "rest"]

[listener.tls]
cert_file = "/etc/bsetup-pushd/tls/fullchain.pem"
key_file  = "/etc/bsetup-pushd/tls/privkey.pem"

[limits]
max_connections_per_addr = 50
rate_limit_enabled       = true
rate_limit_pub_rps       = 50
rate_limit_pub_burst     = 200
rate_limit_sub_rps       = 5
rate_limit_sub_burst     = 20
```

`[paths]` для этого примера не задавайте: модуль строит адреса с `/subws/`, `/pub/` и `/rest/`
после префикса арендатора. Лимиты в примере — стартовые для стенда, не профиль нагрузки.

## Подготовить арендатора

На портале получите `client_id` в административной «Командной PHP-строке»
(`/bitrix/admin/php_command_line.php`, pull 26.100, `pull/lib/sharedserver/client.php:26-40`):

```php
echo \Bitrix\Pull\SharedServer\Client::getPublicLicenseCode(), "\n";
```

Это ещё не меняет режим портала. Хеш DEMO сервер отвергает; копию с тем же ключом лицензии
нельзя объявить рядом с основным порталом на том же облачном процессе.
Переместите `tenants.d/default.toml` в защищённую резервную копию вне маски
`tenants.d/*.toml`, чтобы он больше не загружался. Создайте
`/etc/bsetup-pushd/tenants.d/portal-a.toml`, замените учебный `client_id` фактическим и
положите новый ключ не короче 32 байт в `key_file`. Создайте каталог
`/etc/bsetup-pushd/keys` с владельцем `root:bsetup-pushd` и правами `0750`, файл ключа —
`root:bsetup-pushd` и `0640`. Не задавайте `publish_auth`, `publish_secret` или
`publish_secret_file`. Учебный хеш в примере обязательно заменить.

```toml
# tenants.d/portal-a.toml — облачный арендатор: хеш лицензии, ключ не короче 32 байт
[[tenant]]
id        = "portal-a"
client_id = "0123456789abcdef0123456789abcdef"
key_file  = "/etc/bsetup-pushd/keys/portal-a.key"
algo      = "sha256"
```

## Запустить сервер и переключить портал

[Проверьте конфигурацию](cli.md#проверка-конфигурации) и перезапустите сервис:
`sudo systemctl restart bsetup-pushd`. Через `reload` режим не меняется.
Дождитесь HTTP 200 на `http://127.0.0.1:9090/readyz`.

Теперь из той же «Командной PHP-строки» выставьте опции модуля в порядке формы настроек
(`pull/options.php:60-76`). Замените DNS-имя и ключ своими значениями:

```php
\CPullOptions::SendConfigDie();
\CPullOptions::SetQueueServerMode(\CPullOptions::SERVER_MODE_SHARED);
\Bitrix\Pull\SharedServer\Config::setServerAddress('push.example.test/portal-a');
\Bitrix\Pull\SharedServer\Config::setSignatureKey('<ключ А>');
\Bitrix\Pull\SharedServer\Config::setRegistered(true);
\Bitrix\Main\Config\Option::set('pull', 'signature_algo', 'sha256');
\CPullOptions::SetQueueServerStatus('Y');
\CPullOptions::SetConfigTimestamp();
```

- **Адрес** `push.example.test/portal-a` — хост (и порт, если не `443`) и `id` арендатора **без
  схемы, без
  завершающего `/`, без `?` и `#`**, регистр `id` — как в конфигурации: модуль склеивает адреса
  строкой
  (`pull/lib/sharedserver/config.php:60-102`), и лишний `/` даёт `//` и `400`. Адреса портала
  становятся
  `https://push.example.test/portal-a/pub/`, `wss://push.example.test/portal-a/subws/`, `…/subws/`
  для
  long-polling и `https://push.example.test/portal-a/rest/`; pull.js и мобильный клиент берут их из
  конфигурации как есть.
- **Ключ** подписи в облачном режиме — `shared_server_key` (`Config::setSignatureKey`), а не
  `CPullOptions::SetSignatureKey`: модуль берёт его через `SharedServer\Config::getSignatureKey()`
  (`pull/lib/config.php:265-275`). Он равен `key` арендатора.
- **Алгоритм** — `signature_algo`, значение из `sha1` … `sha512`, равное `algo` арендатора;
  умолчание
  у обоих — `sha1`. Другой алгоритм у портала даёт `malformed_signature` на каждую публикацию
  ([отказы публикации](monitoring.md#отказы-публикации)).
- **Форму настроек модуля** при `registered_on_shared_server != Y` не сохраняют: форма в облачном
  режиме пытается зарегистрироваться на `https://<адрес>/register-client/`
  (`pull/lib/sharedserver/config.php:50-53`), которого у сервера нет (`options.php:67-77`).
  **«Восстановить умолчания»** не нажимают: кнопка стирает опции из `default_option.php` — среди них
  `server_mode` и `signature_algo` (`options.php:39-46`; `default_option.php:42` и `:35`) — и портал
  возвращается в обычный режим с `sha1`.
- **Обратный путь** — форма: «Использовать свой push-сервер» возвращает режим `personal` и снимает
  регистрацию (`options.php:84-94`); адреса `path_to_*` — прежние.

## Проверить доставку

Проверьте «Проверку системы» и получение события в браузере; звонки и открытые линии
проверяйте через `/<id>/rest/`. Если публикация не доходит, ищите
[4026 и неверный префикс](monitoring.md#отказы-публикации) на сервере. Проверки на живом портале
перечислены в [чек-листе приёмки](../../test/acceptance/CHECKLIST.md).

Подпись не защищает от повтора ранее перехваченной публикации. Сервер читает тело до проверки
подписи: не отключайте лимиты тела и частоты. Остаточные риски протокола описывает
[ADR-0076](../adr/0076-pull-shared-mode-without-registration.md). Для возврата уберите
`conf.d/50-cloud.toml` и `tenants.d/portal-a.toml` вне рабочих масок, восстановите сохранённые
файлы обычного режима, проверьте конфигурацию и перезапустите сервер. После готовности верните
сохранённые настройки модуля и проверьте доставку. Если это был переход с Node.js, выполняйте
возврат по [сценарию миграции](migration.md), не запускайте оба сервера на одной инфраструктуре.
