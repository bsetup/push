#!/bin/sh
# init-primary.sh — первый запуск primary на стенде make test/sql-ha
# (test/sql-ha/compose.yaml): роль потоковой репликации и строка pg_hba для
# неё. Учётные данные только тестовые: стенд одноразовый, пароль роли
# репликации лежит рядом со стендом, а не в конфигурации продукта.
#
# Скрипт исполняет официальный entrypoint после initdb и создания базы bspush,
# от имени postgres; PGDATA и POSTGRES_* уже заданы окружением контейнера.
# Остальные настройки репликации (wal_level, max_wal_senders,
# max_replication_slots, wal_keep_size) приходят аргументами команды сервера:
# их изменение требует перезапуска, и ALTER SYSTEM здесь ничего бы не изменил.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<'SQL'
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD 'replpw';
SQL

# Репликация разрешена только по паролю: строка идёт после общей «host all all
# all scram-sha-256» и не подходит под базу all. Дойти до порта можно лишь из
# сети стенда — наружу опубликован только loopback, — поэтому отдельная
# подсеть здесь не перечисляется: compose выбирает её сам.
cat >> "$PGDATA/pg_hba.conf" <<'HBA'

# Стенд test/sql-ha: потоковая репликация из сети compose.
host replication replicator 0.0.0.0/0 scram-sha-256
host replication replicator ::/0 scram-sha-256
HBA
