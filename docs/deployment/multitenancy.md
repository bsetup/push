# Несколько изолированных порталов

Для добавления одного портала возьмите
[образец файла арендатора](../../configs/tenants.d/example.toml).
У каждого портала должны быть свой `id`, ключ и явно заданный `publish_auth`, включая `default`.
Домен в `hosts` или префикс пути выбирают портал, но не дают права публиковать. Двум владельцам,
которые не должны публиковать друг за друга, задайте `basic` и разные секреты; `network` допустим
внутри доверенной сети одного владельца. Адрес `/pub/` остаётся внутренним и с `basic`.

Ключ подписи и отдельный секрет публикации храните в файлах (`key_file`, `publish_secret_file`)
с правами `0640 root:bsetup-pushd` в каталоге `0750`. Для нового секрета подойдёт
`openssl rand -hex 32`; существующий ключ подписи менять при переносе не нужно.

Несколько порталов, у каждого свой пользователь и пул php-fpm. Изоляция держится и для публикации:
портал B не публикует в A (нужен пароль A) и не читает его статистику (служебный слушатель закрыт от
пользователей порталов, ниже). Режим обычный, способ защиты — `basic` у каждого арендатора: при двух
и более `config` и `reload` без явного `publish_auth` отказывают (FR-62).

**Порты ниже 1024.** Слушатели `sub` и `pub` сидят на портах ниже 1024 — `880` и `890`, —
которые непривилегированный пользователь не займёт, пока сервис остановлен или перезапускается.
Порт `1024` и выше сосед по машине занимает в окне перезапуска и получает пароль Basic, события и
подписанные `CHANNEL_ID`. Право слушать такие порты даёт дроп-ин `CAP_NET_BIND_SERVICE`
([systemd](systemd.md), блок
`privileged-ports.conf`), `systemctl daemon-reload` и `systemctl restart bsetup-pushd`; в
`path_to_publish` пишут литерал `127.0.0.1`, не `localhost`. `config` предупреждает о портах
loopback
от 1024 при двух и более `basic` (NFR-35).

```toml
# conf.d/50-listeners.toml — порты ниже 1024: sub — 880, pub и rest — 890
[[listener]]
address = "127.0.0.1:880"
routes  = ["sub"]

[[listener]]
address = "127.0.0.1:890"
routes  = ["pub", "rest"]
```

Сохраните файл `/etc/bsetup-pushd/tenants.d/portals.toml` с правами `0640 root:bsetup-pushd`
(пользователи порталов не входят в группу сервиса). Имя файла может быть любым с окончанием
`.toml`: оба объявления можно и разнести по файлам. `id` каждого арендатора уникален во всём
наборе. `hosts` — домен портала, по которому nginx с `proxy_set_header Host $host` назовёт
арендатора браузера.

Если `portal-a` и `portal-b` заменяют все прежние объявления, вынесите неиспользуемый
`default.toml` за пределы шаблона `tenants.d/*.toml`. Если `default` продолжает обслуживать
портал, сохраните его `id` и ключ и настройте его защиту публикации по тем же правилам.

```toml
# tenants.d/portals.toml — два портала обычного режима, каждый со своим ключом и паролем
[[tenant]]
id                  = "portal-a"
hosts               = ["portal-a.example.ru"]
key_file            = "/etc/bsetup-pushd/keys/portal-a.key"
algo                = "sha256"
publish_auth        = "basic"
publish_secret_file = "/etc/bsetup-pushd/keys/portal-a.publish"

[[tenant]]
id                  = "portal-b"
hosts               = ["portal-b.example.ru"]
key_file            = "/etc/bsetup-pushd/keys/portal-b.key"
algo                = "sha256"
publish_auth        = "basic"
publish_secret_file = "/etc/bsetup-pushd/keys/portal-b.publish"
```

Если вместо файлов секретов используете окружение, задайте `BSPUSH_TENANT_PORTAL_A_KEY`,
`BSPUSH_TENANT_PORTAL_B_KEY` и соответствующие `BSPUSH_TENANT_<ID>_PUBLISH_SECRET`, убрав ключи
`key_file` и `publish_secret_file` из примера. Правила имён —
в [справочнике](../configuration/params.md#переменные-окружения).

[Проверьте конфигурацию](cli.md#проверка-конфигурации). Добавление портала к действующим
слушателям применяет `systemctl reload bsetup-pushd`; смену адресов слушателей —
только `systemctl restart bsetup-pushd`.

**nginx** — блоки [nginx](nginx.md) с `proxy_set_header Host $host` в каждом `location`, а
upstream'ы смотрят на
новые порты. Внутренний `server`-блок [nginx](nginx.md) (`8895`, `/bitrix/pub/`) не нужен — его
убирают:
публикация идёт мимо nginx. Общий nginx на два портала различает их по `server_name`, и `Host`
доходит до сервера; в `tenants.d` у каждого арендатора — свои `hosts`:

```nginx
upstream nodejs_sub {
    keepalive 1024;
    server 127.0.0.1:880;
}

upstream nodejs_pub {
    keepalive 1024;
    server 127.0.0.1:890;
}
```

Публикация идёт мимо nginx: `/bitrix/pub/` у nginx нет вовсе (внутреннего блока `8895` тоже) — PHP
портала пишет сразу на `890` с логином `id` и паролем. Логин называет арендатора, пароль доказывает
право. `.settings.php` портала А (файл читает только пользователь портала):

```php
'path_to_listener_secure'    => 'https://portal-a.example.ru/bitrix/sub/',
'path_to_websocket_secure'   => 'wss://portal-a.example.ru/bitrix/subws/',
'path_to_publish'            => 'http://portal-a:<секрет А>@127.0.0.1:890/bitrix/pub/',
'path_to_publish_web_secure' => 'https://portal-a.example.ru/bitrix/rest/',
'signature_key' => '<ключ А>', 'signature_algo' => 'sha256',
```

**Что разделено.** Портал B с логином `portal-b` публикует только в B. Назвав A другим признаком —
`?clientId=` (если у A задан `client_id`) или `Host` A без пароля A, — он получает `4026`: A —
`basic`,
и признак права не даёт. Логин B вместе с `clientId`, который B не принадлежит, — `4036`; `Host` при
логине не учитывается. Публикация `GET /bitrix/pub/?CHANNEL_ID=…` проходит те же проверки.
Статистика каждого арендатора — метка `tenant` в `/metrics` служебного слушателя, а не маршрут
портала.

**Служебный слушатель** `127.0.0.1:9090` отдаёт `/metrics` с меткой `tenant` каждому локальному
пользователю, а при `pprof_enabled` с loopback в `pprof_allow` — ещё и дампы кучи; `config`
предупреждает о втором при двух и более `basic`. Доступ закрывают правилом nftables по пользователю,
который открывает сокет: мониторингу (`prometheus` — пример) и `root` разрешено, остальным
соединение сбрасывается.

```
# /etc/nftables.d/bsetup-pushd.nft — подключается в /etc/nftables.conf строкой include
table inet bsetup_pushd {
    chain output {
        type filter hook output priority filter; policy accept;
        ip daddr 127.0.0.1 tcp dport 9090 meta skuid != { root, prometheus } reject with tcp reset
    }
}
```

**Остаточные риски** (приняты, [ADR-0075](../adr/0075-publish-auth-per-tenant.md)):

- **Подмена слушателя** в окне перезапуска — закрыта портами ниже 1024 и литералом `127.0.0.1`; порт
  `9090` непривилегированный, но на нём нет ни секретов, ни публикации: занявший его оставляет
  сервис
  без служебного слушателя, и старт отказывает (`address already in use`).
- **`trusted_proxies = ["127.0.0.1/32"]`** (nginx на той же машине) делает соседа «доверенным
  прокси»:
  он подменяет `X-Forwarded-For`. На предел адреса и `rate_limit_pub` для разделения порталов не
  опираются.
- **Служебный слушатель** без правила nftables открыт всем локальным пользователям.

**Проверка.** С машины, где работает сервис: публикация верным паролем доходит до подписчика, чужим
—
отвечена кодом `4026`, а логин портала B вместе с `clientId`, который B не принадлежит, — `4036`.
Ответ —
тело и код `400`:

```bash
# чужой пароль: «4026: Wrong request signature.»
curl -s -w '\n%{http_code}\n' -u portal-a:wrong -X POST --data-binary '{}' \
  'http://127.0.0.1:890/bitrix/pub/?CHANNEL_ID=x'

# логин B с чужим clientId — любым, кроме client_id портала B: «4036: Wrong Client Id.»
curl -s -w '\n%{http_code}\n' -u portal-b:<секрет B> -X POST --data-binary '{}' \
  'http://127.0.0.1:890/bitrix/pub/?CHANNEL_ID=x&clientId=someone-else'
```

И `bsetup_push_publish_auth_refused_total{tenant="portal-a",reason="wrong_password"}` вырос ([отказы
публикации](monitoring.md#отказы-публикации)).
При остановленном сервисе посторонний не займёт порт ниже 1024: непривилегированный
`nc -l 127.0.0.1 890` получает `Permission denied`.

## Если nginx не передаёт Host

nginx роли bitrix-env `Host` не передаёт ([nginx
роли](migration.md#поведение-nginx-после-перезапуска)), и порталы по `Host` не различаются. Тогда
nginx
каждого портала дописывает его префикс: `proxy_pass` с URI заменяет путь совпавшего `location`, и
сервер
срезает сегмент `/<id>/` до сопоставления маршрута ([ADR-0078](../adr/0078-tenant-path-prefix.md)):

Блоки — по образцу [nginx](nginx.md) (`map $http_upgrade $connection_upgrade` — оттуда же):

```nginx
location ^~ /bitrix/subws/ {
    proxy_pass http://127.0.0.1:880/portal-a/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 43800s;
    proxy_send_timeout 43800s;
}

location ^~ /bitrix/sub/ {
    proxy_pass http://127.0.0.1:880/portal-a/bitrix/sub/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 60s;
}

location ^~ /bitrix/rest/ {
    proxy_pass http://127.0.0.1:890/portal-a/bitrix/rest/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    client_max_body_size 2m;
    proxy_read_timeout 10s;
}
```

`hosts` у арендаторов не нужны: подписку и `/bitrix/rest/` называет префикс. `.settings.php` и
публикация — как в настройке выше: `path_to_publish` идёт мимо nginx с логином `id` и паролем.
Конфигурацию nginx роли bitrix-env меню роли может перегенерировать при обновлении — правки ведут
своим
файлом и возвращают после обновления роли ([замена в bitrix-env](migration.md)). `id` арендатора —
латиница, цифры, `.`, `_`, `-`:
не-латинский `id` префиксом недостижим, и `config` предупреждает об этом (FR-64).

## Basic в PHP

**Basic в `path_to_publish`.** PHP-клиент Битрикса сам шлёт `Authorization: Basic` из `userinfo`
адреса (main 26.1000, `lib/web/httpclient.php:858` —
`base64(rawurlencode(логин):rawurlencode(пароль))`),
поэтому портал не настраивают ничем, кроме адреса:
`http://portal-a:<секрет А>@127.0.0.1:890/bitrix/pub/`. Логин — `id` арендатора, он называет портал;
пароль доказывает право публиковать в него. Знаки секрета выбраны так, чтобы кодирование не меняло
их
(`[A-Za-z0-9._~-]`): в main 21.400 заголовок собирается из `userinfo` как введён, и оба варианта
дают
один результат. Условия:

- **Адрес — прямой.** Без редиректа: клиент следует ему и собирает заголовок заново из нового адреса
  (`httpclient.php:313-364`), а в нём пароля нет. Без HTTP-прокси в `http_client_options`
  (`.settings.php`): прокси увидит пароль и, как правило, не достанет до внутреннего адреса.
- **Сервер разбирает Basic только на доверенном маршруте `pub` и только если в наборе есть
  `basic`-арендатор.** `auth_basic` перед `pub` перед единственным `network`-арендатором или
  `Authorization` в браузерном запросе
  ничего не меняют.
- **Утечки — на стороне портала.** Пароль виден тем, кто читает `.settings.php` и опцию модуля
  (форма
  настроек pull показывает адрес администратору); адрес без маскировки уходит в сведения, которые
  модуль security (26.200) отправляет в Битрикс при подключении «Облачного монитора»
  (`security/classes/general/tests/cloud_monitor_request.php:160-161`,
  `security/classes/general/system_information.php:229`); запись `Pull send error; remote endpoint:
  <адрес>` модуля pull 26.100 (`pull/lib/event.php:410`) и скрытый журнал `pull_log_196916_enable`
  (`pull/lib/protobuftransport.php:53`) пишут его в журналы PHP. После подключения облачного
  монитора
  секрет меняют. Портал, у которого эти каналы недопустимы, подключают в облачном режиме: подпись не
  открывает ключа.
- **Смена секрета — с двух сторон.** Новый секрет — файл `publish_secret_file` и `systemctl reload`,
  затем новый адрес на портале; между двумя шагами публикации получают `4026`. Двойного секрета нет.

Заголовок `Host` клиента доходит до сервера, только если nginx его передаёт: блоки [nginx](nginx.md)
ставят
`proxy_set_header Host $host` в каждом `location`, а nginx роли bitrix-env — нет. Его
`location /bitrix/subws/` задаёт свои `proxy_set_header` без `Host`, и серверные `s1.conf` не
наследует, у 8893/8894 серверных нет вовсе — запрос уходит с умолчанием nginx `Host $proxy_host`,
именем upstream (`nodejs_sub`), а `/bitrix/sub/` и `/bitrix/rest/` домена портала — с
`Host $host:80` из `s1.conf`. Несколько порталов по `Host` за nginx роли поэтому не различаются
(`4025`) — им нужен [типовой nginx](nginx.md); одного портала (единственный арендатор `default`) это
не
касается вовсе. Вывод — по правилам наследования `proxy_set_header`, которые сценарий `bitrix-env`
`make test/nginx` подтверждает на `X-Forwarded-For` ([миграция](migration.md)); прогона с двумя
арендаторами за
nginx роли не было.
