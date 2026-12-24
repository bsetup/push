#!/usr/bin/env bash
# deb-lifecycle.sh — жизненный цикл пакета .deb под настоящим systemd без сети.
# Сценарии идут по порядку:
#   - установка, после которой сервис работает с созданным ключом портала;
#     портал без ключа и StartLimitBurst; песочница юнита и пробы работающего
#     сервиса;
#   - перечитывание: второй портал без способа защиты публикации (reload и
#     проверка апгрейда отказывают), затем basic у обоих порталов и изоляция их
#     публикации логином Basic;
#   - порт 443: отказ без дроп-ина CAP_NET_BIND_SERVICE и старт с дроп-ином из
#     документа, пара TLS, заменённая без перезапуска, в том числе хуком
#     certbot из документа; битый файл; ключ переменной в /etc/default;
#   - апгрейды без tty: conffile нетронут или изменён пакетом, правка
#     администратора с вопросом dpkg, конфигурация, которую отвергает новый
#     бинарь, отказ перезапуска, запрет policy-rc.d, отключённый юнит;
#   - удаление, повторная установка с запуском, purge с файлами администратора
#     и установка поверх оставшейся группы.
# Образ стенда без procps (test/acceptance/systemd.Dockerfile). Каждая проверка
# печатает OK или FAIL, любой FAIL — код выхода 1. Харнесс зовёт make test/deb
# (job deb в CI).
#
#   test/acceptance/deb-lifecycle.sh bookworm old.deb new.deb [версия-old версия-new]
#
# old и new — пакеты одной архитектуры (этой машины) с разными версиями,
# new — старше; версии — то, что печатает bsetup-pushd version. Контейнер
# временный, с --network none (NFR-28), и удаляется вместе с томами в любом
# исходе. Имя контейнера — ${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb.
set -euo pipefail

codename=${1:?кодовое имя: bookworm или trixie}
old=${2:?путь к .deb предыдущей версии}
new=${3:?путь к .deb новой версии}
old_version=${4:-}
new_version=${5:-}
case "$codename" in
  bookworm) debian=12 base=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858 ;;
  trixie) debian=13 base=debian:13@sha256:913f6706df59a68922d1dd08f78c2476560a8d367897200a6005b00e5f67c2d5 ;;
  *) echo "неизвестный дистрибутив: $codename" >&2; exit 2 ;;
esac
for f in "$old" "$new"; do
  [ -f "$f" ] || { echo "нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
doc="$here/../../site/content/docs/deployment/systemd.md"
image="bspush-systemd:debian$debian"
name="${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb"
# Предел оценки systemd-analyze security: у юнита без песочницы — 8,3 EXPOSED.
exposure_max=${BSPUSH_EXPOSURE_MAX:-2.5}
# Ключи порталов: default — файлом, portal-b — файлом, ключ default из
# переменной в /etc/default. Все не короче config.MinKeyBytes: короче —
# предупреждение в журнале (ADR-0060).
key=acceptancekeyacceptancekey0123456789
key_b=portalbkeyportalbkeyportalbkey0123456789
env_key=envkeyenvkeyenvkeyenvkeyenvkey0123456789
# Секреты публикации basic не короче config.minPublishSecretBytes и не равны
# ни одному ключу (ADR-0075).
secret=defaultpublishsecretdefaultpublish0123
secret_b=portalbpublishsecretportalbpublish0123
channel=0123456789abcdef0123456789abcdef
channel_b=ee00000000000000000000000000000b
channel_tls=ee0000000000000000000000000000a1
failures=0

cleanup() { docker rm -fv "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }

check() { # check <описание> <команда…>: OK, если команда в контейнере успешна
  local what=$1; shift
  if docker exec "$name" sh -c "$*" >/dev/null 2>&1; then ok "$what"; else fail "$what"; fi
}

# step <описание> <команда…> — подготовка сценария в контейнере: молча при
# успехе, FAIL с хвостом вывода при отказе — прогон идёт дальше, а не
# обрывается set -e.
step() {
  local what=$1 out; shift
  if ! out=$(docker exec "$name" sh -c "$*" 2>&1); then
    fail "подготовка: $what"; printf '%s\n' "$out" | tail -5
  fi
}

run() { docker exec "$name" sh -c "$*"; }

# quiet <описание> <команда…> — команда в контейнере успешна и не печатает
# предупреждений и ошибок: шум в выводе dpkg считается отказом.
quiet() {
  local what=$1 out noise; shift
  if out=$(docker exec "$name" sh -c "$*" 2>&1); then
    noise=$(printf '%s\n' "$out" | grep -Ei 'warning|error|failed|не удалось' || true)
    if [ -z "$noise" ]; then ok "$what"; return; fi
    fail "$what — шум в выводе:"; printf '%s\n' "$noise"
  else
    fail "$what"; printf '%s\n' "$out" | tail -5
  fi
}

# eventually <секунды> <команда…> — ждёт, пока команда в контейнере не станет
# успешной, вместо фиксированного sleep.
eventually() {
  local deadline=$((SECONDS + $1)); shift
  until docker exec "$name" sh -c "$*" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}

mainpid() { run 'systemctl show -p MainPID --value bsetup-pushd' || true; }
sign() { printf %s "$2" | openssl dgst -sha1 -hmac "$1" | awk '{print $NF}'; }

# delivered <описание> <ключ> <канал> [параметры запроса] [аргументы curl]
# [логин:пароль] — публикация на 127.0.0.1:9010 доходит до подписки на
# 127.0.0.1:8010 с подписью ключом, из истории по курсору. Параметры
# (&clientId=…) и аргументы curl (-H 'Host: …') задают арендатора обоих
# запросов, логин Basic предъявляет только публикация (FR-60); метка
# публикации у каждой пробы своя.
probes=0
delivered() {
  local what=$1 k=$2 ch=$3 query=${4:-} head=${5:-} auth=""
  [ -z "${6:-}" ] || auth="-u '$6'"
  probes=$((probes + 1))
  check "$what" \
    "curl -sf -m 2 $head $auth -X POST -H 'message-expiry: 3600' \
       --data-binary '{\"module_id\":\"probe\",\"command\":\"probe-$probes\",\"params\":{}}' \
       'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$ch$query' &&
     curl -s -m 5 $head 'http://127.0.0.1:8010/bitrix/sub/?CHANNEL_ID=$ch.$(sign "$k" "$ch")$query&mid=00000000010000000000000000&revision=19' |
       grep -q '\"command\":\"probe-$probes\"'"
}

# refused <описание> <ключ> <канал> — подпись ключом арендатор default не
# принимает: 400 с кодом 4010. Сошедшаяся подпись без курсора встала бы в
# долгий опрос и не ответила бы за 5 секунд — тоже FAIL.
refused() {
  check "$1" \
    "test \"\$(curl -s -m 5 -o /tmp/refused -w '%{http_code}' 'http://127.0.0.1:8010/bitrix/sub/?CHANNEL_ID=$3.$(sign "$2" "$3")&revision=19')\" = 400 &&
     grep -q '^4010' /tmp/refused"
}

# pub_refused <описание> <код> <параметры запроса> [аргументы curl] —
# публикация на 127.0.0.1:9010 отвергнута: 400 и код в теле ответа (4026 —
# нет верного пароля, 4036 — признаки называют не того арендатора).
pub_refused() {
  check "$1" \
    "test \"\$(curl -s -m 2 ${4:-} -o /tmp/pub -w '%{http_code}' -X POST -H 'message-expiry: 3600' \
       --data-binary '{\"module_id\":\"probe\",\"command\":\"refused-$2\",\"params\":{}}' \
       'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel$3')\" = 400 && grep -q '^$2: ' /tmp/pub"
}

# same <описание> <получено> <ожидалось> — значения на хосте совпали и не пусты.
same() { if [ -n "$3" ] && [ "$2" = "$3" ]; then ok "$1"; else fail "$1: «$2», ожидалось «$3»"; fi; }

# doc_block <строка> — блок кода site/content/docs/deployment/systemd.md, у которого эта строка
# первая или вторая (за #!/bin/sh). Нет блока — пусто: проверка, которая его
# исполняет, отказывает, и правка документа не сужает её молча.
doc_block() {
  awk -v head="$1" '
    /^```/ { if (inside) { if (hit) { printf "%s", buf; found = 1 } inside = 0; next }
             inside = 1; n = 0; hit = 0; buf = ""; next }
    inside { n++; if (n <= 2 && $0 == head) hit = 1; buf = buf $0 "\n" }
    END { exit found ? 0 : 1 }' "$doc" || true
}

# put_file <путь> <содержимое> — файл в контейнере из строки хоста.
put_file() { printf '%s' "$2" | docker exec -i "$name" sh -c "cat > '$1'"; }

# served <ключи s_client> — серийный номер, который слушатель 127.0.0.1:443
# отдаёт новому рукопожатию: с -servername <имя> — клиенту с SNI, с
# -noservername — без него.
served() { run "openssl s_client -connect 127.0.0.1:443 $1 </dev/null 2>/dev/null | openssl x509 -noout -serial" 2>/dev/null || true; }

# reloads — сколько записей «конфигурация перечитана» в журнале сервиса.
journal='journalctl -u bsetup-pushd -o cat --no-pager'
reloads() { run "$journal | grep -c '\"msg\":\"конфигурация перечитана\"'" || true; }

# applied <описание> <записей до reload> <фрагмент> — процесс применил
# перечитывание: новая запись «конфигурация перечитана» с фрагментом, юнит
# снова active. systemctl reload возвращается раньше, чем процесс применит
# набор (ADR-0070), поэтому проверка ждёт через eventually.
applied() {
  local last="$journal | grep '\"msg\":\"конфигурация перечитана\"'"
  if eventually 10 "test \"\$($last | wc -l)\" -gt $2 && $last | tail -1 | grep -qF '$3'" &&
     eventually 10 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = active'; then
    ok "$1"
  else
    fail "$1"
  fi
}

# same_pid, new_pid <описание> <MainPID до> — сервис активен, MainPID тот же
# или другой. MainPID до обязан быть процессом: пустой или 0 (сервис не
# работал) — FAIL.
same_pid() {
  check "$1" "test -n '$2' && test '$2' != 0 && systemctl is-active bsetup-pushd &&
    test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" = '$2'"
}
new_pid() {
  check "$1" "test -n '$2' && test '$2' != 0 && systemctl is-active bsetup-pushd &&
    test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" != '$2'"
}

# fresh_starts — снять счёт стартов юнита (reset-failed). StartLimitBurst
# считает каждый старт за StartLimitIntervalSec, в том числе try-restart
# апгрейда; systemd 257 (Debian 13) не сбрасывает счёт и daemon-reload.
# Сценарии идут подряд за секунды, и без сброса перед каждым из них очередной
# старт отказал бы по StartLimitBurst и скрыл причину сценария.
fresh_starts() { step "счёт стартов юнита снят" 'systemctl reset-failed bsetup-pushd'; }

docker build -q -t "$image" --build-arg BASE="$base" -f "$here/systemd.Dockerfile" "$here" >/dev/null
cleanup
docker run -d --name "$name" --privileged --cgroupns=host --network none \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw "$image" >/dev/null
docker cp "$old" "$name:/old.deb"
docker cp "$new" "$name:/new.deb"
eventually 30 'systemctl is-system-running 2>/dev/null | grep -Eq "running|degraded"' || true
noninteractive='export DEBIAN_FRONTEND=noninteractive'

echo "== версии пакетов"
check "новая версия старше прежней (кандидат младше выпуска)" \
  'dpkg --compare-versions "$(dpkg-deb -f /old.deb Version)" lt "$(dpkg-deb -f /new.deb Version)"'
# Пакеты апгрейдов собираются тут же из нового: распаковать, дописать строку
# в conffile, поднять версию, запечатать — тем же dpkg-deb, gzip ради
# скорости. conf — conffile изменён пакетом, conf2 — изменён ещё раз,
# next1…next4 — conffile тот же, что у conf2, выше только версия.
check "пакеты апгрейдов собраны из нового: conf, conf2, next1…next4" \
  'pack() { sed -i "s/^Version: .*/Version: $base+$1/" /x/DEBIAN/control &&
            dpkg-deb -Zgzip --build --root-owner-group /x "/$1.deb" >/dev/null; }
   base=$(dpkg-deb -f /new.deb Version) && rm -rf /x && dpkg-deb -R /new.deb /x &&
   echo "# изменение в пакете" >> /x/etc/bsetup-pushd/config.toml && pack conf &&
   echo "# ещё изменение в пакете" >> /x/etc/bsetup-pushd/config.toml && pack conf2 &&
   pack next1 && pack next2 && pack next3 && pack next4'

echo "== установка без сети: сервис работает сразу (ADR-0073)"
check "dpkg -i проходит" "$noninteractive; dpkg -i /old.deb </dev/null"
check "группа и пользователь сервиса заведены" 'getent group bsetup-pushd && id bsetup-pushd'
check "каталог данных 0750 и принадлежит сервису" 'test "$(stat -c %a:%U:%G /var/lib/bsetup-pushd)" = 750:bsetup-pushd:bsetup-pushd'
check "каталог журналов 0750 и принадлежит сервису" 'test "$(stat -c %a:%U:%G /var/log/bsetup-pushd)" = 750:bsetup-pushd:bsetup-pushd'
check "основной файл 0640 root:bsetup-pushd" 'test "$(stat -c %a:%U:%G /etc/bsetup-pushd/config.toml)" = 640:root:bsetup-pushd'
check "conf.d и tenants.d — 2750 root:bsetup-pushd" \
  'test "$(stat -c %a:%U:%G /etc/bsetup-pushd/conf.d /etc/bsetup-pushd/tenants.d | sort -u)" = 2750:root:bsetup-pushd'
check "портал default — 0640 root:bsetup-pushd, ключ — 64 знака hex" \
  'test "$(stat -c %a:%U:%G /etc/bsetup-pushd/tenants.d/default.toml)" = 640:root:bsetup-pushd &&
   grep -Eq "^key = \"[0-9a-f]{64}\"$" /etc/bsetup-pushd/tenants.d/default.toml'
check "/etc/default/bsetup-pushd пакет не ставит" '! test -e /etc/default/bsetup-pushd'
check "лицензии на месте" 'test -s /usr/share/doc/bsetup-pushd/copyright && test -s /usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES'
check "сервис включён и запущен" 'systemctl is-enabled bsetup-pushd && systemctl is-active bsetup-pushd'
check "/readyz: хранилище SQLite открыто" 'curl -sf -m 2 --retry 20 --retry-delay 1 --retry-all-errors http://127.0.0.1:9090/readyz'
[ -z "$old_version" ] || check "bsetup-pushd version — $old_version" "test \"\$(bsetup-pushd version)\" = '$old_version'"
# Ключ созданного портала подписывает подписку. Нет файла — FAIL, а не обрыв
# всего прогона: под set -e упавшая подстановка завершила бы скрипт без
# строки FAIL.
if generated=$(run 'sed -n "s/^key = \"\(.*\)\"$/\1/p" /etc/bsetup-pushd/tenants.d/default.toml') &&
   [ -n "$generated" ]; then
  delivered "ключ tenants.d/default.toml подписывает подписку: публикация доходит" "$generated" "$channel"
else
  fail "ключ tenants.d/default.toml подписывает подписку: ключа из файла не прочитать"
fi

echo "== портал без ключа подписи"
step "ключ default опустошён" "sed -i 's/^key = .*/key = \"\"/' /etc/bsetup-pushd/tenants.d/default.toml"
run 'systemctl restart bsetup-pushd' >/dev/null 2>&1 || true
if eventually 60 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = failed'; then
  ok "юнит останавливается в состоянии failed"
else
  fail "юнит останавливается в состоянии failed"
fi
check "перезапуски упираются в StartLimitBurst" 'test "$(systemctl show -p NRestarts --value bsetup-pushd)" -le 5'
check "журнал называет причину — ключ подписи портала" "$journal | grep -q 'tenants.d/default.toml): key: ключ подписи пуст'"

echo "== ключ портала задан; песочница"
step "сервис остановлен, failed снят" 'systemctl stop bsetup-pushd; systemctl reset-failed bsetup-pushd'
step "ключ default вписан" "sed -i 's/^key = .*/key = \"$key\"/' /etc/bsetup-pushd/tenants.d/default.toml"
check "сервис стартует с ключом" 'systemctl start bsetup-pushd'
# Type=notify (ADR-0071): systemctl start возвращается, когда процесс
# обслуживает, поэтому проба отвечает сразу, без повторов.
check "/healthz отвечает сразу за systemctl start" 'curl -sf -m 2 http://127.0.0.1:9090/healthz'
check "строки Status у готового сервиса нет" 'test -z "$(systemctl show -p StatusText --value bsetup-pushd)"'
check "/readyz: хранилище SQLite доступно из песочницы" 'curl -sf -m 2 --retry 20 --retry-delay 1 --retry-all-errors http://127.0.0.1:9090/readyz'
check "/metrics с коллектором процесса" 'curl -sf -m 2 http://127.0.0.1:9090/metrics | grep -q "^process_start_time_seconds "'
check "публикация на доверенный маршрут" \
  "curl -sf -m 2 -X POST --data-binary '{\"ok\":1}' 'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel'"
check "база — 0640 и принадлежит сервису (UMask=0027)" 'test "$(stat -c %a:%U /var/lib/bsetup-pushd/store.db)" = 640:bsetup-pushd'
score=$(run 'systemd-analyze security bsetup-pushd --no-pager' 2>/dev/null | sed -n 's/^→ Overall exposure level for bsetup-pushd.service: \([0-9.]*\).*/\1/p' || true)
echo "     systemd-analyze security: ${score:-?}"
check "оценка systemd-analyze security не выше $exposure_max" "test -n '$score' && awk 'BEGIN { exit !($score <= $exposure_max) }'"

echo "== перечитывание: второй портал без способа защиты публикации отвергается (FR-62)"
# При двух порталах браузер находит портал по hosts: они у каждого, у default
# это адреса проб 127.0.0.1:8010 и :9010; публикацию называет client_id.
# Способ защиты публикации при двух и более порталах объявляется у каждого.
# Без него отказывают и reload, и проверка конфигурации перед перезапуском
# апгрейда (ADR-0074), а работает прежний процесс с прежним набором. Апгрейд
# здесь — повторная установка той же версии: dpkg проходит ту же ветку postinst.
pid=$(mainpid)
step "default получил hosts и client_id" \
  "printf '%s\n' 'hosts = [\"127.0.0.1:8010\", \"127.0.0.1:9010\"]' 'client_id = \"default\"' >> /etc/bsetup-pushd/tenants.d/default.toml"
step "tenants.d/portal-b.toml с hosts и client_id, без publish_auth" \
  "umask 027; printf '%s\n' '[[tenant]]' 'id = \"portal-b\"' 'key = \"$key_b\"' 'hosts = [\"portal-b.test\"]' \
     'client_id = \"portal-b\"' > /etc/bsetup-pushd/tenants.d/portal-b.toml"
check "systemctl reload отказывает" '! systemctl reload bsetup-pushd'
undeclared='арендатор "portal-b" (/etc/bsetup-pushd/tenants.d/portal-b.toml): publish_auth не объявлен'
if eventually 5 "$journal | grep -qF '$undeclared'"; then
  ok "журнал называет портал без publish_auth"
else
  fail "журнал называет портал без publish_auth"
fi
same_pid "сервис активен, MainPID прежний" "$pid"
check "dpkg -i отказывает: проверка перед перезапуском отвергла набор" "$noninteractive; ! dpkg -i /old.deb </dev/null >/tmp/dpkg.out 2>&1"
check "вывод называет портал без publish_auth и говорит, что работает прежний процесс" \
  "grep -qF '$undeclared' /tmp/dpkg.out && grep -q 'работает прежний процесс' /tmp/dpkg.out"
check "пакет недонастроен (iF)" 'dpkg -l bsetup-pushd | grep -q "^iF"'
same_pid "сервис активен, MainPID прежний" "$pid"
delivered "прежний процесс обслуживает прежний набор: default без способа защиты" "$key" "$channel"

echo "== перечитывание: basic у обоих порталов — portal-b добавлен без перезапуска (FR-57, FR-60)"
before=$(reloads)
step "default — basic с секретом" \
  "printf '%s\n' 'publish_auth = \"basic\"' 'publish_secret = \"$secret\"' >> /etc/bsetup-pushd/tenants.d/default.toml"
step "portal-b — basic с секретом" \
  "printf '%s\n' 'publish_auth = \"basic\"' 'publish_secret = \"$secret_b\"' >> /etc/bsetup-pushd/tenants.d/portal-b.toml"
check "systemctl reload проходит" 'systemctl reload bsetup-pushd'
applied "процесс применил перечитывание: portal-b добавлен, default изменён, юнит снова active" \
  "$before" '"added":["portal-b"],"removed":[],"changed":["default"]'
same_pid "перечитывание не перезапускало процесс: MainPID прежний" "$pid"
fresh_starts
check "dpkg --configure -a проходит: проверка принимает набор" "$noninteractive; dpkg --configure -a </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
new_pid "сервис перезапущен на проверенном наборе" "$pid"
pid=$(mainpid)

echo "== публикация двух порталов basic: логин называет портал, пароль доказывает право (FR-59, FR-60)"
delivered "default по своему Host — логином default" "$key" "$channel" '' '' "default:$secret"
delivered "portal-b по своему Host — логином portal-b" "$key_b" "$channel_b" '' "-H 'Host: portal-b.test'" "portal-b:$secret_b"
delivered "portal-b по clientId — логином portal-b" "$key_b" "$channel_b" '&clientId=portal-b' '' "portal-b:$secret_b"
refused "ключ portal-b подписи default не проходит: арендаторы разделены" "$key_b" "$channel"
pub_refused "логин portal-b с clientId default — 4036" 4036 '&clientId=default' "-u 'portal-b:$secret_b'"
pub_refused "без учётных данных по Host default — 4026" 4026 ''
pub_refused "без учётных данных по clientId portal-b — 4026" 4026 '&clientId=portal-b'
pub_refused "логин portal-b без пароля — 4026" 4026 '' "-u 'portal-b:'"
pub_refused "логин portal-b с паролем default — 4026" 4026 '' "-u 'portal-b:$secret'"
check "GET /bitrix/pub/ логином portal-b с паролем default — 4026" \
  "test \"\$(curl -s -m 2 -u 'portal-b:$secret' -o /tmp/pub -w '%{http_code}' 'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel_b')\" = 400 &&
   grep -q '^4026: ' /tmp/pub"
check "GET /bitrix/pub/ логином portal-b с его паролем — 200" \
  "curl -sf -m 2 -u 'portal-b:$secret_b' -o /dev/null 'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel_b'"
# Host при логине не учитывается: публикация логином portal-b на адрес
# default (Host 127.0.0.1:9010) уходит portal-b, и подписчик default того же
# канала её не видит: история default по курсору приходит без неё.
probes=$((probes + 1))
check "логин portal-b с Host default: публикация доходит до portal-b" \
  "curl -sf -m 2 -u 'portal-b:$secret_b' -X POST -H 'message-expiry: 3600' \
     --data-binary '{\"module_id\":\"probe\",\"command\":\"probe-$probes\",\"params\":{}}' \
     'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel' &&
   curl -s -m 5 'http://127.0.0.1:8010/bitrix/sub/?CHANNEL_ID=$channel.$(sign "$key_b" "$channel")&clientId=portal-b&mid=00000000010000000000000000&revision=19' |
     grep -q '\"command\":\"probe-$probes\"'"
check "у default той публикации нет" \
  "curl -s -m 5 -o /tmp/sub-default 'http://127.0.0.1:8010/bitrix/sub/?CHANNEL_ID=$channel.$(sign "$key" "$channel")&mid=00000000010000000000000000&revision=19';
   grep -q '\"command\":\"probe-' /tmp/sub-default && ! grep -q '\"command\":\"probe-$probes\"' /tmp/sub-default"

echo "== порт 443: дроп-ин CAP_NET_BIND_SERVICE из документа (NFR-36), пара TLS без перезапуска (FR-63)"
# Docker даёт контейнеру net.ipv4.ip_unprivileged_port_start=0: любой порт
# открывается без права, и отказ без дроп-ина не воспроизвёлся бы. Стенд
# возвращает умолчание ядра — 1024. Слушатель 443 — третий, рядом с парой
# пакета: список [[listener]] фрагмента заменяет список целиком. Браузер
# идёт на него напрямую и называет портал префиксом пути /default/ (FR-65).
tls=/etc/bsetup-pushd/tls fragment=/etc/bsetup-pushd/conf.d/50-tls.toml
echo "     ip_unprivileged_port_start контейнера: $(run 'cat /proc/sys/net/ipv4/ip_unprivileged_port_start' 2>/dev/null || echo '?')"
check "ip_unprivileged_port_start = 1024 записан и действует" \
  'echo 1024 > /proc/sys/net/ipv4/ip_unprivileged_port_start && test "$(cat /proc/sys/net/ipv4/ip_unprivileged_port_start)" = 1024'
for p in a b c; do
  step "пара $p выписана на push.example.test" \
    "mkdir -p /root/pki/$p && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 \
       -subj /CN=push.example.test -addext subjectAltName=DNS:push.example.test \
       -keyout /root/pki/$p/privkey.pem -out /root/pki/$p/fullchain.pem 2>/dev/null"
done
serial_a=$(run 'openssl x509 -noout -serial -in /root/pki/a/fullchain.pem' 2>/dev/null || true)
serial_b=$(run 'openssl x509 -noout -serial -in /root/pki/b/fullchain.pem' 2>/dev/null || true)
serial_c=$(run 'openssl x509 -noout -serial -in /root/pki/c/fullchain.pem' 2>/dev/null || true)
# put <пара> — каждый файл в tls/ атомарно: install во временные имена рядом и mv; reload — после обоих.
put() {
  step "пара $1 положена в tls/: временные имена и mv" \
    "install -m 0640 -o root -g bsetup-pushd /root/pki/$1/fullchain.pem $tls/.fullchain.pem.new &&
     install -m 0640 -o root -g bsetup-pushd /root/pki/$1/privkey.pem $tls/.privkey.pem.new &&
     mv -f $tls/.privkey.pem.new $tls/privkey.pem && mv -f $tls/.fullchain.pem.new $tls/fullchain.pem"
}
step "каталог tls/ — 0750 root:bsetup-pushd" "install -d -m 0750 -o root -g bsetup-pushd $tls"
put a
step "conf.d/50-tls.toml: слушатель 127.0.0.1:443 с парой tls/" \
  "umask 027; printf '%s\n' '[[listener]]' 'address = \"127.0.0.1:8010\"' 'routes = [\"sub\"]' \
     '[[listener]]' 'address = \"127.0.0.1:9010\"' 'routes = [\"pub\", \"rest\"]' \
     '[[listener]]' 'address = \"127.0.0.1:443\"' 'routes = [\"sub\"]' '[listener.tls]' \
     'cert_file = \"$tls/fullchain.pem\"' 'key_file = \"$tls/privkey.pem\"' > $fragment"
fresh_starts
check "без дроп-ина перезапуск отказывает: 443 не открыть без права" '! systemctl restart bsetup-pushd'
if eventually 10 "$journal | grep -q 'слушатель 127.0.0.1:443: .*permission denied — порт ниже 1024 открывает только право CAP_NET_BIND_SERVICE'"; then
  ok "журнал называет дроп-ин CAP_NET_BIND_SERVICE"
else
  fail "журнал называет дроп-ин CAP_NET_BIND_SERVICE"
fi
step "сервис остановлен, failed снят" 'systemctl stop bsetup-pushd; systemctl reset-failed bsetup-pushd'
dropin_head='# /etc/systemd/system/bsetup-pushd.service.d/privileged-ports.conf'
dropin_text=$(doc_block "$dropin_head")
if [ -n "$dropin_text" ] && run 'mkdir -p /etc/systemd/system/bsetup-pushd.service.d' &&
   put_file "${dropin_head#\# }" "$dropin_text"; then
  ok "дроп-ин взят из site/content/docs/deployment/systemd.md"
else
  fail "дроп-ин взят из site/content/docs/deployment/systemd.md: блока «$dropin_head» нет"
fi
check "с дроп-ином сервис стартует на 443" 'systemctl daemon-reload && systemctl start bsetup-pushd'
pid=$(mainpid)
check "процесс получил одно право — CAP_NET_BIND_SERVICE" \
  "test -n '$pid' && test '$pid' != 0 &&
   test \"\$(sed -n 's/^CapBnd:\t//p' /proc/$pid/status)\" = 0000000000000400 &&
   test \"\$(sed -n 's/^CapEff:\t//p' /proc/$pid/status)\" = 0000000000000400"
same "443 отдаёт пару a клиенту с SNI" "$(served '-servername push.example.test')" "$serial_a"
same "443 отдаёт пару a клиенту без SNI" "$(served -noservername)" "$serial_a"
check "срок сертификата 443 — в метрике" \
  "curl -sf -m 2 http://127.0.0.1:9090/metrics | grep -q '^bsetup_push_tls_cert_not_after_seconds{listener=\"127.0.0.1:443\"} '"
# Подписка long-polling по TLS на паре a без курсора паркуется до
# transport.defaultPollTimeout.
step "long-polling по TLS удержан на паре a" \
  "rm -f /tmp/held.out /tmp/held.code"
docker exec -d "$name" sh -c "curl -sk -m 60 -o /tmp/held.out -w '%{http_code}' \
  'https://127.0.0.1:443/default/bitrix/sub/?CHANNEL_ID=$channel_tls.$(sign "$key" "$channel_tls")&revision=19' >/tmp/held.code"
if eventually 10 "curl -sf -m 2 http://127.0.0.1:9090/metrics | grep -q '^bsetup_push_connections{transport=\"longpoll\"} 1'"; then
  ok "подписка по TLS с префиксом /default/ ждёт публикации"
else
  fail "подписка по TLS с префиксом /default/ ждёт публикации"
fi
put b
check "systemctl reload после замены пары проходит" 'systemctl reload bsetup-pushd'
if eventually 10 "test \"\$(openssl s_client -connect 127.0.0.1:443 -servername push.example.test </dev/null 2>/dev/null | openssl x509 -noout -serial)\" = '$serial_b'"; then
  ok "новое рукопожатие с SNI получает пару b"
else
  fail "новое рукопожатие с SNI получает пару b"
fi
same "без SNI — тоже пара b" "$(served -noservername)" "$serial_b"
same_pid "пару заменил reload: MainPID прежний" "$pid"
probes=$((probes + 1))
check "удержанный на паре a long-polling получает публикацию после замены" \
  "curl -sf -m 2 -u 'default:$secret' -X POST -H 'message-expiry: 3600' \
     --data-binary '{\"module_id\":\"probe\",\"command\":\"probe-$probes\",\"params\":{}}' \
     'http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$channel_tls'"
if eventually 10 "test \"\$(cat /tmp/held.code 2>/dev/null)\" = 200 && grep -q '\"command\":\"probe-$probes\"' /tmp/held.out"; then
  ok "соединение, открытое до замены пары, живо и доставляет"
else
  fail "соединение, открытое до замены пары, живо и доставляет"
fi
hook_head='# /usr/local/sbin/bsetup-pushd-tls — хук certbot: новая пара TLS в /etc/bsetup-pushd/tls/'
hook_text=$(doc_block "$hook_head")
step "каталог сертификата certbot с парой c" \
  'mkdir -p /root/le/live/push.example.test && cp /root/pki/c/fullchain.pem /root/pki/c/privkey.pem /root/le/live/push.example.test/'
if [ -n "$hook_text" ] && put_file /usr/local/sbin/bsetup-pushd-tls "$hook_text" &&
   run 'chmod 0755 /usr/local/sbin/bsetup-pushd-tls'; then
  ok "хук certbot взят из site/content/docs/deployment/systemd.md"
else
  fail "хук certbot взят из site/content/docs/deployment/systemd.md: блока «$hook_head» нет"
fi
check "хук с RENEWED_LINEAGE проходит" 'RENEWED_LINEAGE=/root/le/live/push.example.test /usr/local/sbin/bsetup-pushd-tls'
if eventually 10 "test \"\$(openssl s_client -connect 127.0.0.1:443 -noservername </dev/null 2>/dev/null | openssl x509 -noout -serial)\" = '$serial_c'"; then
  ok "после хука 443 отдаёт пару c"
else
  fail "после хука 443 отдаёт пару c"
fi
same_pid "хук не перезапускал процесс: MainPID прежний" "$pid"
check "tls/ — 0750 root:bsetup-pushd, пара — 0640 root:bsetup-pushd, временных файлов нет" \
  "test \"\$(stat -c %a:%U:%G $tls)\" = 750:root:bsetup-pushd &&
   test \"\$(stat -c %a:%U:%G $tls/fullchain.pem $tls/privkey.pem | sort -u)\" = 640:root:bsetup-pushd &&
   test \"\$(ls -A $tls | sort | tr '\n' ' ')\" = 'fullchain.pem privkey.pem '"
check "в журнале — две подмены пары" \
  "test \"\$($journal | grep '\"msg\":\"пара TLS перечитана\"' | grep -c '\"changed\":true')\" -ge 2"

echo "== 443 снят: дроп-ин, фрагмент и tls/ убраны"
step "дроп-ин, фрагмент, tls/ и хук убраны" \
  "rm -r /etc/systemd/system/bsetup-pushd.service.d $fragment $tls /usr/local/sbin/bsetup-pushd-tls && systemctl daemon-reload"
fresh_starts
check "перезапуск без 443 проходит" 'systemctl restart bsetup-pushd'
pid=$(mainpid)
check "443 не слушается" '! curl -sk -m 2 -o /dev/null https://127.0.0.1:443/'
delivered "default — логином default, как прежде" "$key" "$channel" '' '' "default:$secret"

echo "== перечитывание: битый файл портала отвергается до сигнала"
step "битый tenants.d/broken.toml" "printf '%s\n' '[[tenant]]' 'id = \"broken\"' 'key = ' > /etc/bsetup-pushd/tenants.d/broken.toml"
check "systemctl reload отказывает" '! systemctl reload bsetup-pushd'
if eventually 5 "$journal | grep -q '^reload: /etc/bsetup-pushd/tenants.d/broken.toml: разбор TOML'"; then
  ok "журнал называет битый файл"
else
  fail "журнал называет битый файл"
fi
same_pid "сервис активен, MainPID прежний" "$pid"
delivered "default работает с прежним набором" "$key" "$channel" '' '' "default:$secret"
delivered "portal-b работает с прежним набором" "$key_b" "$channel_b" '&clientId=portal-b' '' "portal-b:$secret_b"
step "битый файл убран" 'rm /etc/bsetup-pushd/tenants.d/broken.toml'

echo "== перечитывание: ключ default переменной в /etc/default (ADR-0070)"
# Окружение работающего процесса снаружи не меняется; новое приносит
# подкоманда ExecReload, которой systemd читает EnvironmentFile заново.
before=$(reloads)
step "/etc/default/bsetup-pushd с BSPUSH_TENANT_DEFAULT_KEY" \
  "umask 077; echo 'BSPUSH_TENANT_DEFAULT_KEY=$env_key' > /etc/default/bsetup-pushd"
check "systemctl reload проходит" 'systemctl reload bsetup-pushd'
applied "процесс применил окружение reload: default изменён, юнит снова active" "$before" '"added":[],"removed":[],"changed":["default"]'
same_pid "MainPID прежний" "$pid"
delivered "ключ из переменной подписывает" "$env_key" "$channel" '' '' "default:$secret"
refused "ключ из файла подписи больше не проходит — 4010" "$key" "$channel"

echo "== апгрейд без tty: conffile нетронут и в пакете не менялся"
fresh_starts
pid=$(mainpid)
check "dpkg -i новой версии без флагов проходит" "$noninteractive; dpkg -i /new.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
new_pid "сервис активен на новом бинаре" "$pid"
[ -z "$new_version" ] || check "bsetup-pushd version — $new_version" "test \"\$(bsetup-pushd version)\" = '$new_version'"
delivered "default — ключом из /etc/default" "$env_key" "$channel" '' '' "default:$secret"
delivered "portal-b — ключом файла" "$key_b" "$channel_b" '&clientId=portal-b' '' "portal-b:$secret_b"

echo "== апгрейд без tty: нетронутый conffile, изменённый пакетом, заменяется молча"
fresh_starts
pid=$(mainpid)
check "dpkg -i без флагов проходит — вопроса нет" "$noninteractive; dpkg -i /conf.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "config.toml — версия пакета, ни .dpkg-dist, ни .dpkg-old рядом" \
  'grep -q "изменение в пакете" /etc/bsetup-pushd/config.toml &&
   ! test -e /etc/bsetup-pushd/config.toml.dpkg-dist && ! test -e /etc/bsetup-pushd/config.toml.dpkg-old'
new_pid "сервис активен на новом пакете" "$pid"

echo "== апгрейд без tty: conffile правил администратор, и пакет его изменил"
fresh_starts
step "правка администратора в config.toml" 'echo "# правка администратора" >> /etc/bsetup-pushd/config.toml'
pid=$(mainpid)
check "без флагов dpkg отказывает на вопросе о conffile" "$noninteractive; ! dpkg -i /conf2.deb </dev/null"
same_pid "работает прежний процесс" "$pid"
check "с --force-confdef --force-confold проходит" "$noninteractive; dpkg -i --force-confdef --force-confold /conf2.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "правка администратора сохранена, файл пакета — рядом" \
  'grep -q "правка администратора" /etc/bsetup-pushd/config.toml && grep -q "ещё изменение в пакете" /etc/bsetup-pushd/config.toml.dpkg-dist'
check "сервис активен" 'systemctl is-active bsetup-pushd'

echo "== апгрейд: конфигурацию отвергает новый бинарь — работает прежний процесс (ADR-0074)"
# Отвергает конфигурация, а не версия: бинари обоих пакетов одни и те же.
# Переменную из /etc/default проверка до перезапуска читает, как юнит, а
# работающий процесс её не видит.
fresh_starts
pid=$(mainpid)
step "BSPUSH_SERVER_MODE=bogus в /etc/default/bsetup-pushd" 'echo BSPUSH_SERVER_MODE=bogus >> /etc/default/bsetup-pushd'
check "dpkg -i отказывает" "$noninteractive; ! dpkg -i /next1.deb </dev/null >/tmp/dpkg.out 2>&1"
check "вывод называет причину и говорит, что работает прежний процесс" \
  "grep -q 'server.mode = \"bogus\"' /tmp/dpkg.out && grep -q 'работает прежний процесс' /tmp/dpkg.out"
check "пакет недонастроен (iF)" 'dpkg -l bsetup-pushd | grep -q "^iF"'
same_pid "сервис активен, MainPID прежний" "$pid"
check "метки перезапуска нет: перезапуска не было" '! test -e /var/lib/bsetup-pushd/.postinst-restart-pending'
check "проверка не оставила юнита run-* в failed (--collect)" \
  'test -z "$(systemctl list-units --state=failed --no-legend --plain "run-*")"'
delivered "прежний процесс обслуживает" "$env_key" "$channel" '' '' "default:$secret"
step "переменная убрана" "sed -i '/^BSPUSH_SERVER_MODE=/d' /etc/default/bsetup-pushd"
check "dpkg --configure -a проходит" "$noninteractive; dpkg --configure -a </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
new_pid "сервис перезапущен на новом пакете" "$pid"
check "правка администратора сохранена без вопроса: пакет conffile не менял" 'grep -q "правка администратора" /etc/bsetup-pushd/config.toml'

echo "== апгрейд: перезапуск отказывает — отказ виден (ADR-0074)"
# Environment= дроп-ина проверка до перезапуска не видит
# (site/content/docs/deployment/upgrade.md): её конфигурация проходит, а ExecStartPre юнита — нет. Причина
# отказа сверяется по журналу: отказ по StartLimitBurst выглядел бы так же.
dropin=/etc/systemd/system/bsetup-pushd.service.d
bogus="$journal | grep -c 'server.mode = \"bogus\"'"
fresh_starts
before=$(run "$bogus" || true)
step "дроп-ин Environment=BSPUSH_SERVER_MODE=bogus" \
  "mkdir -p $dropin && printf '%s\n' '[Service]' 'Environment=BSPUSH_SERVER_MODE=bogus' > $dropin/bogus.conf"
check "dpkg -i отказывает" "$noninteractive; ! dpkg -i /next2.deb </dev/null >/tmp/dpkg.out 2>&1"
check "вывод: новая версия не запустилась, причина — в журнале" \
  "grep -q 'не запустилась' /tmp/dpkg.out && grep -q 'journalctl -u bsetup-pushd' /tmp/dpkg.out"
if eventually 10 "test \"\$($bogus)\" -gt ${before:-0}"; then
  ok "причина — ExecStartPre отверг server.mode из дроп-ина, а не StartLimitBurst"
else
  fail "причина — ExecStartPre отверг server.mode из дроп-ина, а не StartLimitBurst"
fi
check "пакет недонастроен (iF), метка перезапуска стоит" \
  'dpkg -l bsetup-pushd | grep -q "^iF" && test -d /var/lib/bsetup-pushd/.postinst-restart-pending'
# Restart=always повторяет старт до StartLimitBurst. Дроп-ин убирается, когда
# юнит уже в failed: иначе автоперезапуск поднял бы его сам, и повтор настройки
# ничего бы не доказал.
if eventually 30 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = failed'; then
  ok "сервис не работает: автоперезапуски исчерпаны, юнит в failed"
else
  fail "сервис не работает: автоперезапуски исчерпаны, юнит в failed"
fi
step "дроп-ин убран" "rm -r $dropin && systemctl daemon-reload"
# Сразу после отказа и без reset-failed со стороны стенда: systemd 257
# (Debian 13) отверг бы старт как слишком частый, и повтор настройки снимает
# failed сам.
check "dpkg --configure -a сразу после правки проходит" "$noninteractive; dpkg --configure -a </dev/null"
check "пакет ii, сервис активен, метка снята" \
  'dpkg -l bsetup-pushd | grep -q "^ii" && systemctl is-active bsetup-pushd && ! test -e /var/lib/bsetup-pushd/.postinst-restart-pending'

echo "== апгрейд при запрете policy-rc.d (101)"
fresh_starts
pid=$(mainpid)
step "policy-rc.d отвечает 101" "printf '%s\n' '#!/bin/sh' 'exit 101' > /usr/sbin/policy-rc.d && chmod 0755 /usr/sbin/policy-rc.d"
check "dpkg -i проходит" "$noninteractive; dpkg -i /next3.deb </dev/null >/tmp/dpkg.out 2>&1"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
same_pid "перезапуска не было: работает прежний процесс" "$pid"
check "вывод говорит о запрете и велит systemctl restart bsetup-pushd" \
  "grep -q 'policy-rc.d запретил перезапуск' /tmp/dpkg.out && grep -q 'systemctl restart bsetup-pushd' /tmp/dpkg.out"
step "policy-rc.d убран, сервис перезапущен вручную" \
  'rm /usr/sbin/policy-rc.d && systemctl reset-failed bsetup-pushd && systemctl restart bsetup-pushd'

echo "== апгрейд отключённого администратором сервиса"
fresh_starts
step "systemctl disable --now" 'systemctl disable --now bsetup-pushd'
check "dpkg -i проходит" "$noninteractive; dpkg -i /next4.deb </dev/null"
check "пакет ii, юнит по-прежнему отключён и не запущен" \
  'dpkg -l bsetup-pushd | grep -q "^ii" && test "$(systemctl is-enabled bsetup-pushd)" = disabled && ! systemctl is-active bsetup-pushd'
check "администратор включает и запускает сервис" 'systemctl enable --now bsetup-pushd'

echo "== остановка"
fresh_starts
pid=$(mainpid)
check "systemctl stop укладывается в TimeoutStopSec и завершается штатно" \
  'systemctl stop bsetup-pushd && test "$(systemctl show -p Result --value bsetup-pushd)" = success'
# Запись берётся у остановленного процесса по PID: «остановка завершена» есть
# в журнале у каждого процесса, остановленного раньше.
check "последняя запись остановленного процесса — «остановка завершена»" \
  "test -n '$pid' && test '$pid' != 0 &&
   journalctl _PID=$pid -o cat --no-pager | grep '^{' | tail -1 | grep -q 'остановка завершена'"
step "сервис запущен снова" 'systemctl start bsetup-pushd'

echo "== удаление и повторная установка"
quiet "dpkg -r включённого сервиса проходит без предупреждений" 'dpkg -r bsetup-pushd </dev/null'
check "сервис остановлен и замаскирован (deb-systemd-helper mask)" \
  '! systemctl is-active bsetup-pushd && test "$(systemctl is-enabled bsetup-pushd 2>/dev/null)" = masked'
check "данные, конфигурация и порталы остались" \
  'test -f /var/lib/bsetup-pushd/store.db && test -f /etc/bsetup-pushd/config.toml &&
   test -f /etc/bsetup-pushd/tenants.d/default.toml && test -f /etc/bsetup-pushd/tenants.d/portal-b.toml'
# Повторно ставится тот же пакет, что сняли: его conffile совпадает с
# записанным у dpkg, и правка администратора остаётся без вопроса.
check "повторная установка того же пакета проходит" "$noninteractive; dpkg -i /next4.deb </dev/null"
check "автозапуск возвращается: администратор его не снимал (dh_installsystemd)" 'systemctl is-enabled bsetup-pushd'
check "сервис снова запущен: повторная установка — с нуля, а не try-restart (ADR-0073)" 'systemctl is-active bsetup-pushd'
check "ключ портала администратора не тронут" "grep -qx 'key = \"$key\"' /etc/bsetup-pushd/tenants.d/default.toml"
delivered "порталы работают: default — ключом из /etc/default" "$env_key" "$channel" '' '' "default:$secret"

echo "== purge"
quiet "dpkg -P проходит без предупреждений" 'dpkg -P bsetup-pushd </dev/null'
check "данные, журналы, конфигурация, фрагменты и порталы удалены" \
  '! test -e /var/lib/bsetup-pushd && ! test -e /var/log/bsetup-pushd && ! test -e /etc/bsetup-pushd'
check "состояние юнита снято: ни ссылок, ни маски, ни записи deb-systemd-helper" \
  '! test -L /etc/systemd/system/multi-user.target.wants/bsetup-pushd.service && ! test -L /etc/systemd/system/bsetup-pushd.service &&
   ! test -e /var/lib/systemd/deb-systemd-helper-enabled/bsetup-pushd.service.dsh-also'
check "/etc/default/bsetup-pushd администратора вычистка не трогает" 'test -s /etc/default/bsetup-pushd'
check "учётная запись сохранена намеренно" 'id bsetup-pushd'
step "администратор убрал свой /etc/default/bsetup-pushd" 'rm /etc/default/bsetup-pushd'

echo "== установка поверх оставшейся группы без пользователя"
step "пользователь удалён, группа осталась" 'userdel bsetup-pushd 2>/dev/null; getent group bsetup-pushd >/dev/null || groupadd --system bsetup-pushd'
check "dpkg -i проходит" "$noninteractive; dpkg -i /old.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "пользователь заведён в оставшуюся группу" 'test "$(id -gn bsetup-pushd)" = bsetup-pushd'
check "после вычистки установка — первая: новый портал, сервис запущен" \
  'grep -Eq "^key = \"[0-9a-f]{64}\"$" /etc/bsetup-pushd/tenants.d/default.toml && systemctl is-active bsetup-pushd'

echo "== purge с файлами администратора в /etc/bsetup-pushd"
# Пару TLS site/content/docs/deployment/systemd.md советует держать в /etc/bsetup-pushd/tls/.
# Вычистка снимает своё, каталог остаётся с файлами администратора; о
# непустом каталоге dpkg предупреждает сам, поэтому здесь не quiet.
step "пара TLS администратора в tls/" 'mkdir -p /etc/bsetup-pushd/tls && echo cert > /etc/bsetup-pushd/tls/fullchain.pem'
check "dpkg -P проходит" 'dpkg -P bsetup-pushd </dev/null'
check "conffile, фрагменты и порталы удалены, пара TLS — на месте" \
  '! test -e /etc/bsetup-pushd/config.toml && ! test -e /etc/bsetup-pushd/conf.d && ! test -e /etc/bsetup-pushd/tenants.d &&
   test -s /etc/bsetup-pushd/tls/fullchain.pem'

echo "== итог $codename: $failures проверок не прошло"
[ "$failures" -eq 0 ]
