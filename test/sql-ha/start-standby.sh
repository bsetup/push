#!/bin/sh
# Том принадлежит root, поэтому PGDATA перед запуском postgres передаётся ему.
set -eu

: "${PGDATA:=/var/lib/postgresql/data/pgdata}"
export PGDATA

mkdir -p "$PGDATA"
chown postgres:postgres "$PGDATA"
chmod 700 "$PGDATA"

# Healthcheck primary может пройти до готовности к репликации.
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
