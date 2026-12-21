# nginx перед bsetup-pushd

При сетевой защите маршрут `/bitrix/pub/` должен быть закрыт от внешней сети. В публичном
vhost оставьте подписку и `/bitrix/rest/`, а публикацию направьте на loopback или внутренний
слушатель с сетевым ограничением. Список `trusted_proxies` называет доверенные источники
адреса клиента, а не тех, кому разрешена публикация. Для нескольких владельцев нужны
[раздельные учётные данные](multitenancy.md) или [облачная подпись](cloud-mode.md).

Блоки ниже используют upstream'ы `nodejs_sub` и `nodejs_pub` и набор `location` подписки и
`/bitrix/rest/`, как в роли `push-server` bitrix-env. В чистой установке их подключают к
существующему TLS-vhost портала; мобильные порты 8893/8894 и внутренний блок публикации 8895
добавляют только при необходимости. Upstream'ы указывают на слушатели пакета
`127.0.0.1:8010` и `127.0.0.1:9010`.

У nginx, который настроила роль bitrix-env, upstream'ов восемь — порты оригинала; ему отвечает
образец `conf.d/bitrix-env.toml`, и менять такой nginx не нужно
([замена в bitrix-env](migration.md)).

## Собрать конфигурацию

1. Вставьте `map` и upstream'ы в контекст `http`, например в подключаемый файл `conf.d`.
2. Сохраните набор `location` как `bx/conf/im_subscrider.conf` относительно каталога nginx.
   Подключите его к существующему TLS-vhost портала (третий блок показывает место `include`,
   а не второй vhost на то же имя). Используйте фактический домен и его сертификат.
3. Четвёртый блок ставьте только при использовании портов 8893/8894. Для проверки мобильных
   адресов из [настроек pull](../configuration/bitrix.md) они должны быть доступны проверяющему.
4. Для PHP на том же хосте отдельный `server` на 8895 не нужен: PHP обращается к loopback:9010.
   Если PHP вынесен, настройте пятый блок на внутреннем адресе и оставьте `allow` только для
   web-узлов. Если nginx и push на разных машинах, откройте backend только для nginx.
5. Выполните на хосте nginx `sudo nginx -t`, затем `sudo systemctl reload nginx` только после
   успешной проверки. Из внешней сети запрос на `/bitrix/pub/` не должен дойти до push-сервера;
   убедитесь по конфигурации vhost и журналам. Проверьте подписку и доставку из портала.

```nginx
# http { ... }
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream nodejs_sub {
    keepalive 1024;
    server 127.0.0.1:8010;
}

upstream nodejs_pub {
    keepalive 1024;
    server 127.0.0.1:9010;
}
```

```nginx
# bx/conf/im_subscrider.conf: подписка и /bitrix/rest/ — в server-блок портала и в 8893/8894
location ^~ /bitrix/subws/ {
    proxy_pass http://nodejs_sub/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_max_temp_file_size 0;
    proxy_read_timeout 43800s;   # долгоживущий WS; сервер сам пингует не реже раза в 120 с
    proxy_send_timeout 43800s;
}

location ^~ /bitrix/sub/ {
    proxy_pass http://nodejs_sub/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_max_temp_file_size 0;
    proxy_read_timeout 60s;      # long-polling: сервер сам не держит дольше 40 с (FR-13)
}

location ^~ /bitrix/rest/ {
    proxy_pass http://nodejs_pub/bitrix/rest/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    client_max_body_size 2m;     # больше limits.max_payload: лишнее отвергает сам сервер
    proxy_read_timeout 10s;
}
```

```nginx
# server-блок портала (TLS-домен): подписка и /bitrix/rest/ — и ничего доверенного
server {
    listen 443 ssl;
    server_name portal.example.com;

    ssl_certificate     /etc/nginx/tls/portal.example.com.crt;
    ssl_certificate_key /etc/nginx/tls/portal.example.com.key;

    include bx/conf/im_subscrider.conf;

    # ...остальные location портала
}
```

```nginx
# мобильные порты 8893/8894: тот же набор location, остальное — запрещено
server {
    listen 8893;
    listen 8894 ssl;
    server_name _;

    ssl_certificate     /etc/nginx/tls/portal.example.com.crt;
    ssl_certificate_key /etc/nginx/tls/portal.example.com.key;

    include bx/conf/im_subscrider.conf;

    location / {
        deny all;
    }
}
```

```nginx
# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется
server {
    listen 10.0.0.5:8895;
    server_name _;

    location ^~ /bitrix/pub/ {
        allow 127.0.0.1;
        allow 10.0.0.0/24;       # сеть web-узлов, не 0.0.0.0/0
        deny all;
        proxy_pass http://nodejs_pub/bitrix/pub/;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_ignore_client_abort on;   # PHP не ждёт ответа — см. ниже
        client_max_body_size 2m;        # больше limits.max_payload: лишнее отвергает сам сервер
        proxy_read_timeout 5s;
    }

    location / {
        deny all;
    }
}
```

Четыре правила, которые блоки держат и которые легко потерять при переносе:

- **`X-Forwarded-For` выставляет каждый `location`.** Без заголовка сервер видит адресом клиента
  nginx, и журнал, метрики и ограничитель частоты (FR-36) считают всех клиентов одним
  (`$proxy_add_x_forwarded_for` дописывает адрес клиента к цепочке, а сервер читает её справа
  налево до первого недоверенного, [ADR-0045](../adr/0045-bounded-client-resources.md)). Адрес nginx
  обязан быть в `security.trusted_proxies` — в конфигурации пакета и во фрагменте bitrix-env это
  `127.0.0.1/32`; nginx на другом хосте — его адрес туда же, фрагментом `conf.d`. Заголовку от
  клиента, пришедшего не из доверенной сети, сервер не верит вовсе (NFR-20). К доступу на
  `/bitrix/pub/` список отношения не имеет: это сети прокси, которым верят в адресе клиента, а не
  источники, допущенные к публикации.

  В список входят адреса самих прокси — nginx и балансировщиков, — а не сеть, где они стоят.
  Сервер верит заголовку любого пира из списка, поэтому клиент из доверенной сети (интранет офиса,
  соседняя машина в той же `10.0.0.0/8`) подменяет `X-Forwarded-For` и выбирает себе адрес: журнал
  пишет выдуманный, ограничитель частоты (FR-36) и предел соединений на адрес
  ([ADR-0056](../adr/0056-connection-limits.md)) считают каждый новый адрес новым клиентом. Пресет
  `cluster` доверяет `10.0.0.0/8` как примеру — в бою сузьте список до `/32` (`/128`) каждого
  прокси.
- **`proxy_pass` с URI в prefix-`location`.** С путём в `proxy_pass` nginx передаёт серверу
  нормализованный путь — `..`, `%2e%2e` и `//` уже разобраны, — и запрос `/bitrix/pub/../rest/`,
  выбравший открытый наружу `location /bitrix/rest/`, приходит на сервер как `/bitrix/rest/`, а не
  как доверенная публикация. Сервер такой путь отвергает и сам
  ([ADR-0033](../adr/0033-canonical-request-target.md)) — это второй рубеж для конфигураций, где
  путь в
  `proxy_pass` невозможен (regex-`location` шаблонов bitrix-env).
- **8893/8894 повторяют `im_subscrider` bitrix-env.** Порты — для `path_to_mobile_listener` и
  `path_to_mobile_listener_secure` (`http://<домен>:8893/bitrix/sub/`), и за ними тот же
  набор путей, что на домене портала: `/bitrix/sub/`, `/bitrix/subws/`, `/bitrix/rest/`, остальное —
  `403`. Блок с `location /` и `proxy_pass …/bitrix/subws/` удваивал бы путь и отвечал бы на
  апгрейд `400`.
- **`client_max_body_size` больше `limits.max_payload`.** Умолчание nginx — 1 МиБ, ровно
  `max_payload`, и тело сверх предела nginx отвергал первым — своим `413` в HTML без CORS и без
  записи
  в журнале сервера. Предел nginx с запасом над `max_payload` оставляет решение
  серверу: `413` с CORS, запись «тело запроса больше предела» и метрика. Подняли `max_payload` —
  поднимите и `client_max_body_size` на `/bitrix/pub/` и `/bitrix/rest/`.

`/bitrix/sub/` уходит на сервер путём `/bitrix/subws/`, как в шаблоне bitrix-env (`rewrite` там,
путь
в `proxy_pass` здесь), — но не потому, что сервер иначе запрос не принял бы: слушатель с `sub` в
`routes` регистрирует сразу оба пути, `paths.sub` и `paths.subws`, и long-polling по буквальному
`/bitrix/sub/` он тоже обслуживает. HTTP-маршруты он сравнивает по префиксу, WebSocket-апгрейд —
точно
(FR-15). Два внешних пути нужны nginx: long-polling и WebSocket живут в разных `location` — с разным
`proxy_read_timeout` и разной обработкой `Connection`/`Upgrade`.

`proxy_ignore_client_abort on` на `/bitrix/pub/` — зеркало серверного поведения: ответ `200`
отдаётся до фактической записи в хранилище, PHP ставит таймаут чтения ответа в одну секунду и сам
ответ не разбирает ([ADR-0004](../adr/0004-unconfirmed-publish.md)). Без этой директивы nginx считал
бы
обрыв соединения клиентом сигналом остановить проксирование, что для fire-and-forget-публикации
избыточно и может оборвать её раньше, чем сервер успеет прочитать тело.

Конфиг из этого раздела проверяет `make test/nginx` (`test/nginx/run.sh`, job `nginx` в CI): блоки
извлекаются из документа по первой строке-комментарию, `nginx -t` их принимает, а запросы pull.js и
PHP через каждый блок доходят до сервера на конфигурации пакета как есть; тот же сценарий
прогоняется и на шаблонах bitrix-env (regex-`location` без пути в `proxy_pass`) перед сервером с
фрагментом bitrix-env, где обходы `..` отвергает сам сервер.

## PHP на другой машине без внутреннего nginx

Если PHP должен публиковать напрямую, а nginx подписки остаётся на хосте push-сервера,
замените пакетную пару одним фрагментом `/etc/bsetup-pushd/conf.d/listeners.toml`.
Подставьте внутренний адрес хоста вместо `10.0.0.11`; в файрволе допустите к `9010` только
PHP и nginx, которому нужен `/bitrix/rest/`.

```toml
# conf.d/listeners.toml — публикация из закрытой сети, подписка за локальным nginx
[[listener]]
address = "127.0.0.1:8010"
routes = ["sub"]

[[listener]]
address = "10.0.0.11:9010"
routes = ["pub", "rest"]
```

Фрагмент заменяет оба слушателя. В upstream `nodejs_pub` подставьте тот же внутренний адрес,
а в `security.trusted_proxies` — фактический адрес подключения самого nginx. У PHP
`path_to_publish = 'http://10.0.0.11:9010/bitrix/pub/'`. Выполните
[проверку конфигурации](cli.md#проверка-конфигурации), перезапустите push-сервис и примените
nginx после `nginx -t`. Из внешней сети порты push-сервера не открывайте.
