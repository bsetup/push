# Локальная проверка из исходников

## Быстрый старт

В корне репозитория соберите бинарь и запустите пресет `standalone`: SQLite, без внешних сервисов
(нужны Bash, Go 1.27, `make`, `curl` и `openssl`). Это не установка для портала. Освободите
порты 8080, 9010 и 9090. Обе оболочки откройте в корне репозитория без `set -x`. В первом
терминале выполните блок: он положит ключ и путь к тестовой базе в приватный временный файл,
а перед запуском выведет только присваивание `env_file=…` с путём к этому файлу.

```bash
make build &&
  env_file=$(
    set -eu
    umask 077
    file=$(mktemp "${TMPDIR:-/tmp}/bspush-quickstart.XXXXXXXX")
    trap 'rm -f -- "$file"' EXIT
    key=$(openssl rand -hex 32)
    printf 'export BSPUSH_TENANT_DEFAULT_KEY=%q\nexport BSPUSH_STORE_DSN=%q\n' \
      "$key" "${BSPUSH_STORE_DSN:-./data/quickstart.db}" >"$file"
    trap - EXIT
    printf '%s\n' "$file"
  ) &&
  printf 'env_file=%q\n' "$env_file" &&
  source "$env_file" &&
  ./bin/bsetup-pushd config -config configs/standalone.toml &&
  ./bin/bsetup-pushd serve -config configs/standalone.toml
```

Выбирайте пустую тестовую базу: если `./data/quickstart.db` уже содержит данные, задайте
другой `BSPUSH_STORE_DSN` в первом терминале до запуска блока. Пресет слушает подписку
на `0.0.0.0:8080`, публикацию — на `127.0.0.1:9010`, `/healthz` и метрики — на `127.0.0.1:9090`.

Во втором терминале сначала вставьте строку `env_file=…` из первого, не открывая сам файл.
Затем опубликуйте сообщение в тестовый приватный канал и получите его подпиской. Блок загрузит
тот же ключ и путь к базе; новый ключ не нужен. Запрос подписки содержит подпись канала,
как у клиента портала:

```bash
source "${env_file:?вставьте строку env_file из первого терминала}" && {
  curl -s http://127.0.0.1:9090/healthz
  CHANNEL=0123456789abcdef0123456789abcdef
  SIGNATURE=$(printf '%s' "$CHANNEL" | openssl dgst -sha1 -hmac "$BSPUSH_TENANT_DEFAULT_KEY" | awk '{print $NF}')
  curl -s -X POST -H 'message-expiry: 3600' --data '{"module_id":"demo","command":"hello","params":{}}' \
    "http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$CHANNEL"
  curl -s "http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$CHANNEL.$SIGNATURE&mid=00000000010000000000000000"
}
```

Подписчик получает сообщение в легаси-формате
`#!NGINXNMS!#{…"text":{"module_id":"demo",…}}#!NGINXNME!#`.
Что лежит в хранилище и кто сейчас онлайн, видно и без похода в сервер — подкомандой `inspect`; она
только читает и работает одинаково на любом наборе драйверов
([команда `inspect`](cli.md#inspect)):

```bash
./bin/bsetup-pushd inspect -config configs/standalone.toml -tenants
./bin/bsetup-pushd inspect -config configs/standalone.toml -tenant default -channel "$CHANNEL" -history
```

На новой базе `inspect` покажет арендатора `default` и одну запись истории с `hello`. Остановите
сервер в первом терминале (`Ctrl-C`), удалите временный файл (`rm -f -- "$env_file"`) и в обеих
оболочках выполните `unset env_file BSPUSH_TENANT_DEFAULT_KEY BSPUSH_STORE_DSN`. Цель
`make test/quickstart` выполняет эти три блока в двух оболочках и удаляет свои временные файлы,
не меняя `./data/quickstart.db`.
