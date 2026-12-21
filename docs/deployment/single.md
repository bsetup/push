# Single: история в PostgreSQL, шина и присутствие в Redis

Сначала [установите пакет](debian.md) без правки основного файла. Этот вариант сохраняет один
процесс, но переносит историю с его диска. Понадобятся уже доступные PostgreSQL и Redis в
закрытой сети. Создайте выделенную базу `bspush`; для первого старта роль должна иметь право
DDL. Как разделить права миграции и штатной роли, см. в [правах СУБД](sql.md#права-и-версии).
[Redis](redis.md) должен быть доступен только доверенным узлам, с выделенными учётными данными.

Сохраните фрагмент `/etc/bsetup-pushd/conf.d/20-single.toml`:

```toml
# conf.d/20-single.toml — PostgreSQL и Redis для одного процесса
[server]
mode = "single"

[store]
driver = "postgres"
dsn = "postgres://bspush@pg.example.test:5432/bspush?sslmode=verify-full"

[bus]
driver = "redis"
dsn = "rediss://redis.example.test:6379/0"

[presence]
driver = "redis"
dsn = "rediss://redis.example.test:6379/1"
```

В TOML — только образцы. Создайте `/etc/default/bsetup-pushd` от root с владельцем `root:root`
и правами `0640`. Задайте в нём строки `BSPUSH_STORE_DSN=...`, `BSPUSH_BUS_DSN=...` и
`BSPUSH_PRESENCE_DSN=...`: PostgreSQL и тот же Redis с базами `/0` и `/1` соответственно.
Эти значения перекроют фрагмент. Пароли в строках подключения закодируйте по
[правилам DSN](../configuration/dsn.md). В обоих DSN укажите имена серверов из их сертификатов;
CA обоих серверов уже должен быть доверен системе Debian. Не выключайте проверку сертификатов
для примера. Порты бэкендов не открывайте наружу.

После заполнения файла [проверьте конфигурацию](cli.md#проверка-конфигурации), затем выполните
`sudo systemctl restart bsetup-pushd` — драйверы не меняются через `reload`. Проверьте
`systemctl is-active bsetup-pushd`, `/readyz` на `127.0.0.1:9090` и итоговые драйверы
`postgres/redis/redis`. `/healthz` сам по себе не подтверждает доступ к базе или доставку.
Подключите [обычный портал за nginx](portal.md) или [облачный портал](cloud-mode.md) и проверьте
доставку события.

[Пресет `configs/single.toml`](../../configs/single.toml) сочетает Redis с SQLite; этот рецепт
намеренно меняет Store на PostgreSQL. Переход на `cluster` требует общей инфраструктуры и
[одного активного издателя](cluster.md#один-активный-издатель), а не только смены `server.mode`.
Если запускаете сам пресет, замените в нём `redis.internal:6379` на адрес своего Redis
и проверьте настройки [перед запуском без пакета](binary.md#запуск-с-пресетом-из-репозитория).
