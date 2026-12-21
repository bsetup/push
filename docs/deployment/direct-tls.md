# Прямой TLS и проверка сертификата порталом

## Слушатель на отдельной машине

Портал на ВМ `10.0.0.10`, push на `10.0.0.5`; наружу `push.example.ru` → `10.0.0.5:443`; порталы
различает префикс пути `/<id>/` — браузеры ходят на одно имя и один сертификат. Режим обычный:
порталы
со своими `path_to_*`, публикация — `basic` по закрытой сети. Порт `443` ниже 1024:
[дроп-ин systemd](systemd.md#порты-ниже-1024).
Пара TLS — `/etc/bsetup-pushd/tls/` ([пара и хук certbot](systemd.md#пара-tls)).

```toml
# conf.d/50-listeners.toml — 443: подписка и rest по TLS; публикация — на внутреннем адресе
[[listener]]
address = "0.0.0.0:443"
routes  = ["sub", "rest"]

[listener.tls]
cert_file = "/etc/bsetup-pushd/tls/fullchain.pem"
key_file  = "/etc/bsetup-pushd/tls/privkey.pem"

# Файрвол: к 9010 допущены только ВМ порталов.
[[listener]]
address = "10.0.0.5:9010"
routes  = ["pub"]
```

```toml
# conf.d/60-edge.toml — прямой выход в интернет: пределы адреса и частоты, прокси нет
[security]
trusted_proxies = []

[limits]
max_connections          = 20000
max_connections_per_addr = 50
rate_limit_enabled       = true
rate_limit_sub_rps       = 5
rate_limit_sub_burst     = 20
rate_limit_pub_rps       = 50
rate_limit_pub_burst     = 200
```

Арендаторы — как в [сценарии с Basic](multitenancy.md), без `hosts`. `config` предупредит о двух
вещах, и обе ожидаемы:
предел адреса при пустом `trusted_proxies` («на прямом слушателе без прокси предупреждение можно не
учитывать») и арендатор без `hosts` («браузеры найдут его только по префиксу пути» — так и задумано,
FR-64). `.settings.php` портала А:

```php
'path_to_listener_secure'        => 'https://push.example.ru/portal-a/bitrix/sub/',
'path_to_modern_listener_secure' => 'https://push.example.ru/portal-a/bitrix/sub/',
'path_to_websocket_secure'       => 'wss://push.example.ru/portal-a/bitrix/subws/',
'path_to_publish'                => 'http://portal-a:<секрет А>@10.0.0.5:9010/bitrix/pub/',
'path_to_publish_web_secure'     => 'https://push.example.ru/portal-a/bitrix/rest/',
'signature_key' => '<ключ А>', 'signature_algo' => 'sha256',
```

**Префикс в `path_to_*` — только при прямом подключении к слушателю** или за nginx со своим
`location` на
`/<id>/…`: `location /bitrix/…` роли bitrix-env префикса не пропустит. Незащищённые адреса
(`path_to_listener`, `path_to_websocket`, `path_to_publish_web`) нужны порталу, который отдаётся и
по
HTTP; у слушателя порта `80` нет. Слушатель отвечает только по HTTP/1.1: HTTP/2 на нём выключен,
HTTP/1.1 нужен для апгрейда WebSocket.

**Публикация идёт по закрытой сети открытым HTTP.** `basic` защищает от соседей по сети и от
публикации
в чужой портал; сам пароль в сети открыт тому, кто её слушает, поэтому `10.0.0.0/24` — закрытая
сеть, а
не интернет. `network` — только если файрвол пускает к `10.0.0.5:9010` ВМ одного владельца. Портал,
для
которого пароль в открытой сети недопустим, подключают в облачном режиме ([облачный
режим](cloud-mode.md)).

**Остаточные риски** (приняты, [ADR-0077](../adr/0077-direct-tls-listener.md)):

- **Нет предела TLS-соединений до рукопожатия:** `max_connections` считает принятые, а простой
  keep-alive держит `server.idle_timeout` (120 с). Закрывают файрвол (предел одновременных
  соединений
  с адреса на `443`, `ct count` в nftables) и короткий `idle_timeout`.
- **Оракул.** Префикс неизвестного `id` отвечает `404` против прочих ответов, `4036` у отключённого
  арендатора — подписка из интернета узнаёт существующие `id`. Принято: в облачном режиме `id` и так
  лежит в конфигурации каждого браузера, а `4036` нужен для диагностики.
- **Сертификат один на слушатель** (выбора по SNI нет,
  [ADR-0077](../adr/0077-direct-tls-listener.md)):
  порталам на разных именах — wildcard или список имён в сертификате, либо отдельный слушатель на
  своём
  IP. С префиксом имя одно, и вопрос не встаёт.

**Проверка TLS.** До и после замены пары и `systemctl reload` — разные серийные номера при прежнем
`MainPID` (`openssl s_client -connect 127.0.0.1:443 -servername push.example.ru </dev/null
2>/dev/null |
openssl x509 -noout -serial`; без `-servername` отдаётся та же пара, SNI не нужен).

## Проверка сертификата в PHP

**Проверка сертификата на портале.** PHP при публикации выключает проверку сертификата
(`disableSslVerification()` — `pull/classes/general/pull_channel.php:678`,
`pull/lib/protobuftransport.php:44`), и посредник в сети читает события и повторяет публикации. На
стороне портала это нейтрализуется в main 26.150, 26.700 и 26.1000 (в 21.400 события нет,
промежуточные
версии не проверены): `HttpClient` шлёт событие `main:OnHttpClientBuildRequest` в `buildRequest()`
(`main/lib/web/httpclient.php:901`) до `createHandler()`, где читается `sslVerify` (`:1012`).
Обработчик включает флаг обратно. Регистрировать его можно только через
`\Bitrix\Main\EventManager::getInstance()->addEventHandler`; значение возврата — `null`. В
`local/php_interface/init.php`:

```php
use Bitrix\Main\EventManager;
use Bitrix\Main\Web\Http\RequestEvent;
use Bitrix\Main\Web\HttpClient;

if (!function_exists('bsetupRequireTls')) {
    /**
     * Включает проверку сертификата у запросов HttpClient к хосту $host.
     */
    function bsetupRequireTls(string $host): void
    {
        EventManager::getInstance()->addEventHandler(
            'main',
            'OnHttpClientBuildRequest',
            function (RequestEvent $event) use ($host): void {
                if ($event->getRequest()->getUri()->getHost() !== $host) {
                    return;
                }
                $enable = function (): void {
                    $this->sslVerify = true;
                };
                \Closure::bind($enable, $event->getClient(), HttpClient::class)();
            }
        );
    }
}

bsetupRequireTls('push.example.ru');
```

Замените `push.example.ru` в вызове `bsetupRequireTls` своим именем из адреса портала
(например, `push.example.test`), без порта и пути. У сервиса должен быть сертификат на это имя,
выданный доверенным для PHP центром. Проверка на самоподписанном сертификате — только стенд.

Запросы `HttpClient` к другим хостам не меняются. Две оговорки. Флаг `sslVerify` — внутреннее
свойство main, и обновление ядра может перестать его читать: обработчик тогда молча перестанет
работать. Если в `.settings.php` стоит `http_client_options['sendEvents'] = false`, событие не
шлётся вовсе. Подписочная часть «Проверки системы» ходит собственным сокетом (`fsockopen`, main
26.1000,
`main/classes/general/site_checker.php:442`) и обработчика не видит; публикация проверки — тот же
`CPullChannel::Send` через `HttpClient`, и сертификат при ней проверяется.

**Проверка наличия события и работы обработчика** — после установки и после каждого обновления main:

```bash
grep -n OnHttpClientBuildRequest /var/www/portal/bitrix/modules/main/lib/web/httpclient.php
```

Строка, где `new Http\RequestEvent($this, $request, 'OnHttpClientBuildRequest')`, должна быть; в
версии без неё обработчик не сработает, и защитой остаётся сеть. Работу проверяет скрипт на
самоподписанном хосте: запрос с выключенной проверкой, как у pull, к хосту под обработчиком обязан
отказать, а к хосту без обработчика — пройти.

```php
<?php
// check-push-tls.php — обработчик TLS из init.php действует.
// Запуск от пользователя портала: php check-push-tls.php /var/www/portal
// Нужен самоподписанный сервер на этой же машине:
//   openssl s_server -accept 8443 -www -cert /tmp/self.pem -key /tmp/self.key
use Bitrix\Main\Web\HttpClient;

$_SERVER['DOCUMENT_ROOT'] = $argv[1] ?? '/var/www/portal';
const NO_KEEP_STATISTIC = true;
const NOT_CHECK_PERMISSIONS = true;
require $_SERVER['DOCUMENT_ROOT'] . '/bitrix/modules/main/include/prolog_before.php';

if (!function_exists('bsetupRequireTls')) {
    fwrite(STDERR, "FAIL: init.php не подключён, функции bsetupRequireTls нет\n");
    exit(1);
}
bsetupRequireTls('127.0.0.1');   // та же функция, что защищает push.example.ru

// Запрос так, как его делает pull: проверка сертификата выключена.
$probe = function (string $url): array {
    $client = new HttpClient(['socketTimeout' => 5, 'streamTimeout' => 5]);
    $client->setPrivateIp(true);
    $client->disableSslVerification();
    return [$client->get($url) !== false, implode('; ', $client->getError())];
};

[$plainOk, $plainError] = $probe('https://localhost:8443/');     // хост без обработчика
[$guardedOk, $guardedError] = $probe('https://127.0.0.1:8443/'); // хост под обработчиком

if (!$plainOk) {
    fwrite(STDERR, "FAIL: тестовый сервер не отвечает: $plainError\n");
    exit(1);
}
if ($guardedOk) {
    fwrite(STDERR, "FAIL: самоподписанный сертификат принят — обработчик не включил проверку\n");
    exit(1);
}
echo "OK: хост без обработчика принят, хост под обработчиком отвергнут ($guardedError)\n";
```

```bash
(
  work=$(mktemp -d)
  trap '[ -z "${server:-}" ] || kill "$server"; rm -rf "$work"' EXIT
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
    -keyout "$work/self.key" -out "$work/self.pem" || exit 1
  openssl s_server -accept 127.0.0.1:8443 -www -cert "$work/self.pem" -key "$work/self.key" &
  server=$!
  for _ in {1..20}; do
    curl -kfsS https://127.0.0.1:8443/ >/dev/null 2>&1 && break
    sleep 0.1
  done
  sudo -u portal-a php check-push-tls.php /var/www/portal
)
```

Запустите блок на тестовом хосте со свободным портом 8443, подставив пользователя и каталог
портала. Скрипт печатает `OK` или `FAIL`. Повторяйте его после обновления main.
Затем на тестовом портале проверьте публикацию с TLS: сертификат доверенного центра проходит,
самоподписанный сертификат для того же тестового имени отвергается.

Если версия main не предоставляет событие или проверка обработчика не проходит, не считайте
открытый TLS-маршрут публикации безопасным для PHP. Ограничьте доступ PHP к серверу
изолированной сетью или VPN. После каждого обновления main сначала повторите проверку, затем
подтверждайте доставку в портале. Подпись публикации не заменяет проверку сертификата.
