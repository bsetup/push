# Docker Compose: переключение push и Redis Sentinel

Стенд на одном хосте показывает межузловую доставку и два отдельных отказа: сначала
останавливается издатель `push-a`, затем Redis `master`. `push-b` продолжает принимать новые
подписки и публикации после переключений; сохранение открытых сессий не проверяется. Портал
Bitrix для этого опыта не нужен. Для одного процесса используйте [одиночные примеры](docker.md).

## Подготовить файлы

Нужны Docker Engine 28.0.0 или новее со стандартной изоляцией bridge, Docker Compose v2.23.1
или новее, `curl`, `openssl`, доступ к образам и свободные порты `18080`, `18082`, `19010`, `19091`,
`19092` на `127.0.0.1`. Не запускайте стенд, если проект `bspush-ha-demo` уже существует или порты
заняты. Для сборки из исходников выполните в корне репозитория:

```bash
make package/docker IMAGE=bsetup-pushd:docs-ha
```

Перейдите в новый пустой каталог стенда. Сохраните два блока ниже как `compose.yaml` и
`nginx.conf`. Для [опубликованного образа](release.md#загрузить-образ-oci) замените в блоке ниже
`bsetup-pushd:docs-ha` на `ghcr.io/bsetup/push:<версия>` с выбранным версионным тегом. В этом же
каталоге создайте `.env`: ключ арендатора, пароль Redis с данными и пароль Sentinel — три разных
значения. Запускайте команды для стенда в оболочке без `set -x`.

```bash
unset BSPUSH_IMAGE BSPUSH_TENANT_DEFAULT_KEY REDIS_DATA_PASSWORD REDIS_SENTINEL_PASSWORD
(
  set -euC
  umask 077
  key=$(openssl rand -hex 32)
  data_password=$(openssl rand -hex 32)
  sentinel_password=$(openssl rand -hex 32)
  printf '%s\n' 'BSPUSH_IMAGE=bsetup-pushd:docs-ha' \
    "BSPUSH_TENANT_DEFAULT_KEY=$key" "REDIS_DATA_PASSWORD=$data_password" \
    "REDIS_SENTINEL_PASSWORD=$sentinel_password" > .env
)
```

Не выводите `.env` и `docker compose config` без `--quiet`. Пароли из окружения контейнеров
доступны пользователям с доступом к Docker; это одноразовые секреты для изолированного стенда.
Не подключайте к его сети другие контейнеры: `/bitrix/pub/` внутри неё защищён только сетью.
Не меняйте настройки маршрутизации сети стенда. До Engine 28.0.0 публикация порта на
`127.0.0.1` могла открыть его другим машинам того же L2-сегмента.

```yaml
# compose.yaml: демонстрационный кластер HA
x-redis: &redis
  image: redis:7@sha256:44960b3100c48159a66d28c18b0588c193492e25f7551d60e51dd464fc3eca5b
x-data: &data
  <<: *redis
  environment:
    REDISCLI_AUTH: ${REDIS_DATA_PASSWORD:?задайте пароль Redis}
  healthcheck:
    test: [CMD-SHELL, 'redis-cli ping | grep -qx PONG']
    interval: 1s
    timeout: 3s
    retries: 60
x-sentinel: &sentinel
  <<: *redis
  user: redis
  depends_on:
    master:
      condition: service_healthy
  environment:
    REDISCLI_AUTH: ${REDIS_SENTINEL_PASSWORD:?задайте пароль Sentinel}
    REDIS_DATA_PASSWORD: ${REDIS_DATA_PASSWORD:?задайте пароль Redis}
  entrypoint:
    - sh
    - -ec
    - |
      umask 077
      printf '%s\n' 'port 26379' "requirepass $$REDISCLI_AUTH" \
        'sentinel resolve-hostnames yes' 'sentinel monitor bspush master 6379 2' \
        "sentinel auth-pass bspush $$REDIS_DATA_PASSWORD" \
        'sentinel down-after-milliseconds bspush 2000' \
        'sentinel failover-timeout bspush 10000' > /data/sentinel.conf
      exec redis-sentinel /data/sentinel.conf
  healthcheck:
    test: [CMD-SHELL, "redis-cli -p 26379 SENTINEL ckquorum bspush | grep -q '^OK'"]
    interval: 1s
    timeout: 3s
    retries: 60
x-push: &push
  image: ${BSPUSH_IMAGE:?укажите образ bsetup-pushd}
  stop_grace_period: 45s
  depends_on:
    sentinel-1:
      condition: service_healthy
    sentinel-2:
      condition: service_healthy
    sentinel-3:
      condition: service_healthy
  environment: &push-env
    BSPUSH_SERVER_MODE: cluster
    BSPUSH_STORE_DRIVER: redis
    BSPUSH_BUS_DRIVER: redis
    BSPUSH_PRESENCE_DRIVER: redis
    BSPUSH_TENANT_DEFAULT_KEY: ${BSPUSH_TENANT_DEFAULT_KEY:?задайте ключ подписи портала}
    BSPUSH_STORE_DSN: 'redis+sentinel://:${REDIS_DATA_PASSWORD}@sentinel-1:26379/0?master_name=bspush&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=${REDIS_SENTINEL_PASSWORD}'
    BSPUSH_BUS_DSN: 'redis+sentinel://:${REDIS_DATA_PASSWORD}@sentinel-1:26379/1?master_name=bspush&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=${REDIS_SENTINEL_PASSWORD}'
    BSPUSH_PRESENCE_DSN: 'redis+sentinel://:${REDIS_DATA_PASSWORD}@sentinel-1:26379/2?master_name=bspush&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=${REDIS_SENTINEL_PASSWORD}'
services:
  master:
    <<: *data
    command: [redis-server, --save, '', --appendonly, 'no', --requirepass,
      '${REDIS_DATA_PASSWORD}', --masterauth, '${REDIS_DATA_PASSWORD}']
  replica:
    <<: *data
    depends_on:
      master:
        condition: service_healthy
    command: [redis-server, --save, '', --appendonly, 'no', --requirepass,
      '${REDIS_DATA_PASSWORD}', --masterauth, '${REDIS_DATA_PASSWORD}', --replicaof, master, '6379']
  sentinel-1: *sentinel
  sentinel-2: *sentinel
  sentinel-3: *sentinel
  push-a:
    <<: *push
    environment:
      <<: *push-env
      BSPUSH_SERVER_INSTANCE_SUFFIX: a
    ports: ['127.0.0.1:19091:9090']
  push-b:
    <<: *push
    environment:
      <<: *push-env
      BSPUSH_SERVER_INSTANCE_SUFFIX: b
    ports: ['127.0.0.1:18082:8080', '127.0.0.1:19092:9090']
  edge:
    image: nginx:1.26-alpine
    depends_on: [push-a, push-b]
    ports: ['127.0.0.1:18080:8080', '127.0.0.1:19010:9010']
    configs:
      - source: nginx
        target: /etc/nginx/nginx.conf
configs:
  nginx:
    environment: BSPUSH_NGINX_CONFIG
```

Оба push используют встроенного арендатора `default`, общие Store, Bus и Presence в базах
`0`, `1`, `2` мастера `bspush` и разные суффиксы инстанса. Три Sentinel наблюдают за мастером
с кворумом 2 и сообщают клиентам адреса внутри сети Compose. Их файл настроек должен быть
доступен для записи: Sentinel сохраняет в нём смену мастера. Для Redis и Sentinel порты хоста
не открыты.

```nginx
# nginx.conf: демонстрационный кластер HA
events {}
http {
    map $http_upgrade $connection_upgrade {
        default upgrade;
        ''      close;
    }

    upstream subscribers {
        server push-a:8080;
        server push-b:8080;
    }
    upstream publisher {
        server push-a:9010;
        server push-b:9010 backup;
    }

    proxy_http_version 1.1;
    proxy_connect_timeout 1s;
    # Без non_idempotent: уже отправленный POST не повторяется на другом узле.
    proxy_next_upstream error timeout;

    server {
        listen 8080;
        location ^~ /bitrix/subws/ {
            proxy_pass http://subscribers/bitrix/subws/;
            proxy_set_header Upgrade $http_upgrade;
            proxy_set_header Connection $connection_upgrade;
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_max_temp_file_size 0;
            proxy_read_timeout 43800s;
            proxy_send_timeout 43800s;
        }
        location ^~ /bitrix/sub/ {
            proxy_pass http://subscribers/bitrix/subws/;
            proxy_set_header Connection "";
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_max_temp_file_size 0;
            proxy_read_timeout 60s;
        }
        location ^~ /bitrix/rest/ {
            proxy_pass http://publisher/bitrix/rest/;
            proxy_set_header Connection "";
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            client_max_body_size 2m;
            proxy_read_timeout 10s;
        }
        location / { return 404; }
    }

    server {
        listen 9010;
        location ^~ /bitrix/pub/ {
            proxy_pass http://publisher/bitrix/pub/;
            proxy_set_header Connection "";
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_ignore_client_abort on;
            client_max_body_size 2m;
            proxy_read_timeout 5s;
        }
        location / { return 404; }
    }
}
```

Порт `18080` принимает только подписку и REST, `19010` — только публикацию. Порт `18082` нужен,
чтобы попасть на подписку `push-b` без балансировки; `19091` и `19092` — внешние пробы двух
процессов. Параметры маршрутов разобраны в [руководстве по nginx](nginx.md). Стенд передаёт
`X-Forwarded-For`, но не добавляет доверия этому заголовку в настройках образа. nginx OSS не
опрашивает `/readyz`: здесь используются пассивные признаки отказа upstream.

## Запустить и проверить доставку

Из каталога стенда передайте Compose содержимое `nginx.conf`: Compose поместит его в контейнер
без привязки к файловой системе хоста Docker. После `up --wait` проверьте конфигурацию nginx
и дайте обоим `/readyz` до 60 секунд на ответ HTTP 200: у push-контейнеров нет Compose healthcheck.
На входе подписки `/bitrix/pub/` должен вернуть `404`. Если проверка не проходит, посмотрите
`demo logs --tail 40` локально и не переходите к следующему шагу.

```bash
nginx_config=$(cat nginx.conf && printf .)
export BSPUSH_NGINX_CONFIG="${nginx_config%.}"
demo() { docker compose -p bspush-ha-demo "$@"; }
demo_http() { curl --disable --noproxy '*' "$@"; }
demo config --quiet && demo up -d --wait --wait-timeout 60 && demo exec -T edge nginx -t && (
  deadline=$((SECONDS + 60))
  status() { demo_http -s --max-time "$1" -o /dev/null -w '%{http_code}' "$2"; }
  ready() {
    local remaining=$((deadline - SECONDS)) reply
    (( remaining > 0 )) &&
      reply=$(status "$((remaining < 2 ? remaining : 2))" "http://127.0.0.1:$1/readyz") &&
      [ "$reply" = 200 ]
  }
  until ready 19091 && ready 19092; do
    if (( SECONDS >= deadline )); then
      printf '%s\n' 'Оба /readyz не ответили HTTP 200 за 60 секунд' >&2
      exit 1
    fi
    sleep 1
  done
  reply=$(status 5 http://127.0.0.1:18080/bitrix/pub/) && [ "$reply" = 404 ]
)
```

В той же оболочке подготовьте запросы для одного тестового приватного канала. `subscribe`
пишет тело в `poll.json`, а код ответа — в `poll.status`. После каждого запуска дождитесь
`bsetup_push_connections{transport="longpoll"} 1` в метриках `push-b` до отправки POST.
Проверяйте только чтение метрик, а при истечении времени завершите опыт.

```bash
channel=ab000000000000000000000000000035
key=$(sed -n 's/^BSPUSH_TENANT_DEFAULT_KEY=//p' .env)
signature=$(printf '%s' "$channel" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}')
unset key
pub="http://127.0.0.1:19010/bitrix/pub/?CHANNEL_ID=$channel"
subscribe() {
  demo_http -sS --max-time 60 -o poll.json -w '%{http_code}\n' \
    "http://127.0.0.1:$1/bitrix/sub/?CHANNEL_ID=$channel.$signature&revision=19" > poll.status
}
subscribers() {
  demo_http -fsS --max-time 2 http://127.0.0.1:19092/metrics |
    grep -x 'bsetup_push_connections{transport="longpoll"} 1'
}
publish_once() {
  demo_http -fsS --max-time 5 -o /dev/null -w '%{http_code}\n' -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"$1\",\"params\":{}}" "$pub"
}
```

1. Запустите `subscribe 18082 &`, затем `subscribers`. Когда метрика показывает `1`, выполните
   `publish_once ha-cross` один раз. После `wait` в `poll.status` должно быть `200`, а в
   `poll.json` — `ha-cross`: nginx принял публикацию на `push-a`, подписка пришла на `push-b`.
2. Выполните `demo stop push-a` и дождитесь `200` от `demo_http -sS --max-time 2 -o /dev/null
   -w '%{http_code}\n' "$pub"`. Это **GET статистики**, не публикация; пока nginx отвечает
   `502`, повторяйте только этот GET, не дольше 60 секунд. Затем запустите `subscribe 18080 &`,
   дождитесь `subscribers` и один раз вызовите `publish_once ha-push-failover`. После `wait`
   проверьте `200` и `ha-push-failover` в тех же файлах. Оставьте `push-a` остановленным.
3. До остановки Redis проверьте `demo exec -T replica redis-cli INFO replication`: дождитесь
   `master_link_status:up`. Затем на каждом из трёх Sentinel выполните `demo exec -T sentinel-1
   redis-cli -p 26379 SENTINEL REPLICAS bspush` (подставьте имя сервиса). Дождитесь, пока
   каждый увидит реплику с `master-link-status` равным `ok`: связь с мастером может подняться
   до того, как Sentinel обнаружит кандидата на повышение. Запомните адрес мастера и время
   старта `push-b`, затем остановите `master`:

   ```bash
   master_addr() { demo exec -T sentinel-1 redis-cli -p 26379 SENTINEL get-master-addr-by-name bspush; }
   push_b_start() { docker inspect --format '{{.State.StartedAt}}' "$(demo ps -q push-b)"; }
   before=$(master_addr)
   started=$(push_b_start)
   demo stop master
   ```

4. Повторяйте `master_addr` до появления другого непустого адреса, затем проверьте, что
   `/readyz` на `19092` отвечает `200`, а `push_b_start` возвращает прежнее `started`. На каждое
   ожидание отведите не более 60 секунд. Снова выполните `subscribe 18080 &`, дождитесь
   `subscribers`, отправьте `publish_once ha-redis-failover` один раз и после `wait` проверьте
   `200` и `ha-redis-failover`. Готовность Store не заменяет проверку доставки.

В конце, в том числе при отказе, выполните `demo down -v --remove-orphans` и удалите одноразовый
`.env` и файлы опроса `poll.json` и `poll.status`, затем выполните
`unset BSPUSH_NGINX_CONFIG nginx_config signature`. Из корня репозитория `make test/compose-ha`
извлекает эти два блока и выполняет проверки в своём временном проекте.

## Что стенд не гарантирует

Один хост Compose и один nginx — единые точки отказа. `backup` у nginx не изолирует (не
фенсит) старого издателя: при частичном отказе или возврате `push-a` оба узла могут принимать
публикации. Порядок и сохранность в этом окне не гарантированы
([ADR-0039](../adr/0039-write-before-broadcast.md)). Поэтому в опыте сначала полностью
останавливают `push-a`, и лишь затем публикуют через `push-b`.

Репликация Redis асинхронна: отказ может потерять неподтверждённый хвост или дать окно повтора.
Стенд не обещает нулевых RPO/RTO. Эксплуатационные условия и проверяемые стенды описаны отдельно:
[PostgreSQL: выбор writer](sql.md#переключение-primary) (`make test/sql-ha`) и
[Redis Cluster](redis.md#redis-cluster) (`make test/redis-ha`). Настройки облачного кластера
приведены в [кластерном руководстве](cluster.md).
