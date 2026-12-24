# Один портал в обычном режиме

После настройки [SQLite](single.md#sqlite-без-внешних-сервисов) или
[PostgreSQL и Redis](single.md#postgresql-и-redis) сохраните пакетного арендатора `default`
и соберите [nginx](nginx.md#собрать-конфигурацию) перед слушателями пакета. Для PHP
на том же хосте адрес публикации — `http://127.0.0.1:9010/bitrix/pub/`; публичный nginx его не
проксирует. Браузер использует HTTPS/WSS домена портала для подписки и выбранного REST-адреса.
Для вынесенного PHP, мобильных адресов и «Проверки системы» см. [nginx](nginx.md) и
[переход с bitrix-env](migration.md): дополнительные порты чистая установка не создаёт.

В модуле `pull` выберите «Использовать свой push-сервер». Подставьте имя своего портала в
пример блока `pull` в `.settings.php`. Совместите `signature_key` с `key` из
`/etc/bsetup-pushd/tenants.d/default.toml` (или запишите в этот файл существующий ключ портала и
выполните `sudo systemctl reload bsetup-pushd`). Алгоритм должен совпадать с конфигурацией сервера;
ниже `sha1` — умолчание. [Значения, сохранённые в БД портала](../configuration/bitrix.md),
имеют приоритет над `.settings.php`: исправьте конфликт в форме модуля. Используйте портал через
HTTPS: поля без `_secure` относятся к HTTP-версии портала и не включают её на nginx.
Поле `nginx` управляет настройкой nginx со стороны Bitrix, а не включает маршруты этого рецепта;
не меняйте его без учёта конфигурации портала.

```php
'pull' => array(
    'value' => array(
        'path_to_listener'                 => 'http://portal.example.com/bitrix/sub/',
        'path_to_listener_secure'          => 'https://portal.example.com/bitrix/sub/',
        'path_to_modern_listener'          => 'http://portal.example.com/bitrix/sub/',
        'path_to_modern_listener_secure'   => 'https://portal.example.com/bitrix/sub/',
        'path_to_websocket'                => 'ws://portal.example.com/bitrix/subws/',
        'path_to_websocket_secure'         => 'wss://portal.example.com/bitrix/subws/',
        'path_to_publish'                  => 'http://127.0.0.1:9010/bitrix/pub/',
        'path_to_publish_web'              => 'http://portal.example.com/bitrix/rest/',
        'path_to_publish_web_secure'       => 'https://portal.example.com/bitrix/rest/',
        'nginx_version'                    => '4',
        'nginx_command_per_hit'            => '100',
        'nginx_headers'                    => 'N',
        'push'                             => 'Y',
        'websocket'                        => 'Y',
        'signature_key'                    => '<ключ арендатора на сервере>',
        'signature_algo'                   => 'sha1',
        'guest'                            => 'N',
    ),
),
```

## Проверить доставку

1. Проверьте действующий TLS-vhost и доступ к публикации из внешней сети.

   - При чистой установке следуйте [инструкции nginx](nginx.md#собрать-конфигурацию).
   - В bitrix-env оставьте действующий vhost и не заменяйте конфигурацию роли. Сверьте фактические
     upstream'ы с адресами и портами из раздела
     [«Ключ портала и порты оригинала»](migration.md#ключ-портала-и-порты-оригинала).

   Из внешней сети сделайте пробный запрос к `/bitrix/pub/` через публичный TLS-vhost и отдельно
   через каждый настроенный слушатель публикации, в том числе порт `8895` роли bitrix-env, если
   он есть. По применённой конфигурации и сетевым правилам убедитесь, что ни по одному из этих
   путей запрос не доходит до push-сервера. Отказ от самого push-сервера не считается блокировкой.
2. Откройте портал. В DevTools соединение `wss://…/bitrix/subws/` должно установиться и оставаться
   открытым.
3. Вызовите тестовое событие штатным действием портала и убедитесь, что браузер его получил.

Ни `/readyz`, ни HTTP 200 у публикации сами по себе не подтверждают доставку. Для `4010`, `4012`
и тихого отказа публикации см.
[диагностику доставки и подписки](troubleshooting.md#доставка-и-подписка) и
[параметры модуля pull](../configuration/bitrix.md).

В сетевом режиме любой локальный пользователь, которому доступен порт публикации, может
публиковать. Второму независимому порталу нужен [Basic](multitenancy.md).
