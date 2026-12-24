#!/bin/sh
# Настройки репликации заданы аргументами сервера: их изменение требует перезапуска.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<'SQL'
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD 'replpw';
SQL

# Правило host all all не подходит для replication; доступ снаружи только через loopback.
# Подсеть не фиксируется: compose выбирает её сам.
cat >> "$PGDATA/pg_hba.conf" <<'HBA'

# Стенд test/sql-ha: потоковая репликация из сети compose.
host replication replicator 0.0.0.0/0 scram-sha-256
host replication replicator ::/0 scram-sha-256
HBA
