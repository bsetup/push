#!/bin/sh
# start-standby.sh — запуск standby на стенде make test/sql-ha
# (test/sql-ha/compose.yaml): первый старт наполняет PGDATA потоковой копией
# primary через pg_basebackup -R -X stream, дальше сервер поднимается с уже
# записанным primary_conninfo и standby.signal.
#
# Скрипт — entrypoint контейнера, поэтому работает от root: каталог тома
# принадлежит root, а postgres в него писать не может. pg_basebackup и сам
# сервер идут через gosu от postgres. application_name=standby и пароль роли
# репликации попадают в primary_conninfo, который пишет -R; учётные данные
# только тестовые и живут внутри одноразового стенда.
#
# Синхронное ожидание реплики на primary включается не здесь, а в run.sh после
# state=streaming: иначе первый запуск primary ждал бы реплику, которой ещё нет.
set -eu

: "${PGDATA:=/var/lib/postgresql/data/pgdata}"
export PGDATA

mkdir -p "$PGDATA"
chown postgres:postgres "$PGDATA"
chmod 700 "$PGDATA"

# depends_on ждёт healthcheck primary, но он отвечает и до готовности к
# репликации; ожидание ограничено, чтобы стенд не висел молча.
attempt=0
until pg_isready -h primary -p 5432 -U bspush -d bspush >/dev/null 2>&1; do
  attempt=$((attempt + 1))
  if [ "$attempt" -ge 60 ]; then
    echo "start-standby: primary не отвечает за 30 с" >&2
    exit 1
  fi
  sleep 0.5
done

if [ ! -s "$PGDATA/PG_VERSION" ]; then
  gosu postgres pg_basebackup \
    -D "$PGDATA" \
    -R -X stream --checkpoint=fast \
    -d "host=primary port=5432 user=replicator password=replpw application_name=standby"
fi

exec gosu postgres postgres
