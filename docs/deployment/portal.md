# Один портал в обычном режиме

После настройки [standalone](standalone.md) или [single](single.md) сохраните пакетного арендатора
`default` и соберите [nginx](nginx.md#собрать-конфигурацию) перед слушателями пакета. Для PHP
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

В браузере откройте портал: в DevTools соединение `wss://…/bitrix/subws/` должно подняться и
остаться открытым. Опубликуйте из портала тестовое событие и убедитесь, что браузер его получил;
HTTP 200 у публикации сам по себе доставку не подтверждает. Для `4010`, `4012` и тихого отказа
публикации см. [диагностику](troubleshooting.md) и
[параметры модуля pull](../configuration/bitrix.md).
В сетевом режиме любой локальный пользователь, которому доступен порт публикации, может
публиковать. Второму независимому порталу нужен [Basic](multitenancy.md).
