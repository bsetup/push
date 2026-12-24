+++
title = 'Строки подключения (DSN)'
+++

# Форматы `dsn` по драйверу

Здесь описан синтаксис строк подключения и то, какие параметры дополняют драйверы.
Подготовка служб — в руководствах по [Redis][deploy-db] и [SQL](../deployment/sql.md).

## Экранирование

В URL кодируйте специальные символы в данных, а не в URL целиком. В пароле до `@`
символы `/`, `?`, `#`, `@`, `%` записываются как `%2F`, `%3F`, `%23`, `%40`, `%25`.
В значении параметра после `?` символы `%`, `&`, `+`, `;`, `=`, `#` записываются
как `%25`, `%26`, `%2B`, `%3B`, `%3D`, `%23`. Например, `sentinel_password=a%2Bb` задаёт `a+b`.

Это правило URL, а не формы `ключ=значение` PostgreSQL или записи MySQL с `@tcp(...)`.
Ошибки синтаксиса и запрещённые сочетания параметров перечислены в [проверках](validation.md).

## `memory` и `local`

DSN не используют.

## SQLite (Store)

Формат: путь к файлу (например, `/var/lib/bsetup-pushd/store.db`) или URI `file:` с
параметрами SQLite. Относительный путь отсчитывается от рабочего каталога процесса.

Драйвер дополняет строку параметрами SQLite:
 * `_pragma=journal_mode(WAL)`
 * `_pragma=busy_timeout({store.op_timeout})`
 * `_pragma=synchronous(NORMAL)`
 * `_pragma=journal_size_limit(67108864)`
 * `_txlock=immediate`.

`busy_timeout` по умолчанию равен `store.op_timeout` (5000 мс при умолчаниях): ожидание чужой
блокировки идёт внутри SQLite, и меньший срок операции не действовал бы.

При старте тестируется возможность записи. Целостность файлов до 64 МиБ проверяется
по умолчанию. Параметр `_quick_check=1` включает проверку и для больших файлов, `0` выключает
её. Этот параметр обрабатывает `bsetup-pushd`, драйверу SQLite он не передаётся.
Запись в один файл SQLite из нескольких процессов не поддерживается.

## `redis` (Store, Bus, Presence)

Формат: адрес одного узла, мастера за Sentinel или узла Redis Cluster. Один узел — это
`redis://`, `rediss://` (TLS 1.2 и выше) или сокет Unix `unix:///run/redis/redis.sock`.
Примеры:

* `redis://user:pass@host:6379/0`;
* `redis+sentinel://user:pass@s1:26379/0?master_name=bspush&addr=s2:26379`.

Номер базы разделяет ключи всех трёх портов. Инстансы одной установки должны смотреть на
один Redis и одну базу шины. Разные установки на общем сервере разводят номерами баз или
отдельным Redis. Чтение шины держит своё соединение сверх `bus.max_open_conns`.

### Sentinel

```text
redis+sentinel://[пользователь:пароль@]sentinel-1[:26379][/база]?master_name=имя
    [&addr=sentinel-2:26379&addr=…][&sentinel_username=…][&sentinel_password=…][&параметры]
```

* до «@» — учётные данные Redis с данными мастера и реплик;
* учётные данные Sentinel — параметрами `sentinel_username` и `sentinel_password`;
* `master_name` — имя мастера в конфигурации Sentinel, обязателен;
* узлы сверх первого — параметром `addr=узел:порт`; остальные Sentinel того же мастера
  драйвер находит сам;
* `rediss+sentinel://` — TLS 1.2 и выше к Sentinel и мастеру.

### Redis Cluster

```text
redis+cluster://[пользователь:пароль@]узел-1[:6379][/0][?addr=узел-2:6379&addr=…][&параметры]
```

* узлы сверх первого — параметром `addr=узел:порт`. Остальные узлы драйвер узнаёт у кластера;
* номер базы — только 0 или без пути;
* `rediss+cluster://` — TLS 1.2 и выше ко всем узлам;
* запись и чтение — только на мастерах; параметры `read_only`, `route_by_latency` и
  `route_randomly` отвергаются при проверке конфигурации.

### Параметры адреса

Набор параметров зависит от вида адреса: применяются правила go-redis v9.23.0.
Драйвер меняет следующие значения:

- `pool_size` и `max_active_conns` задаёт соответствующий `max_open_conns`;
- отдельный `pipeline_pool_size` выключается, конвейеры используют общий пул;
- `context_timeout_enabled` включён; `read_timeout` и `write_timeout` из URL сохраняются.
  Если `read_timeout` не задан, он не короче `op_timeout` и умолчания go-redis.

Условия и возможные потери при переключении мастера без перезапуска описаны в
[руководстве по эксплуатации Redis][deploy-db].

## MySQL (Store)

Формат: нотация `go-sql-driver/mysql` (`user:pass@tcp(host:3306)/dbname?parseTime=true`
или `@unix(...)`) либо URL `mysql://user:pass@host:3306/dbname?parseTime=true`.
Перед открытием драйвера URL переводится в нотацию `@tcp(...)`.

Драйвер дополняет строку подключения, если значения не заданы явно:
 * `timeout` — по `op_timeout`;
 * `readTimeout` и `writeTimeout` — не меньше `op_timeout` и 30 секунд;
 * `innodb_lock_wait_timeout` — на пятую часть короче `op_timeout` в целых секундах,
   не меньше одной.

## PostgreSQL (Store)

Формат: URL `postgres://` или `postgresql://`, либо строка `ключ=значение` libpq.
Пример: `postgres://user:pass@host:5432/dbname?sslmode=verify-full`.

В форме libpq значение, содержащее пробел, `'` или `\`, заключите в одинарные кавычки;
внутри них записывайте `'` как `\'`, а `\` как `\\`.

Драйвер дополняет строку подключения, если оператор не задал своих значений:
 * `connect_timeout` — по `op_timeout`;
 * `lock_timeout` — на пятую часть короче;
 * уровень изоляции сессии `default_transaction_isolation = "read committed"`.

При явно заданном `repeatable read` или `serializable` параллельные партии одного арендатора
могут получить `40001`. Конфликт допускает повтор всей партии в пределах `op_timeout`,
но при постоянной конкуренции успех не гарантирован.

PostgreSQL принимает список адресов — и в URL, и в форме ключ=значение:

```text
postgresql://bspush:password@pg-a:5432,pg-b:5432/bspush?target_session_attrs=read-write&connect_timeout=1
host=pg-a,pg-b port=5432,5432 user=bspush password='password' dbname=bspush target_session_attrs=read-write connect_timeout=1
```

Процесс `bsetup-pushd` только выбирает writer при подключении и восстанавливает на нём прежние
пулы. Требования к внешнему HA-менеджеру — в разделе [«Переключение primary»][postgres-ha].

## `sql` (Presence) и `tenants.dsn`

Используются форматы MySQL, PostgreSQL и SQLite. Схема URL не чувствительна к регистру.
В режиме `cluster` драйвер присутствия `sql` требует сетевой СУБД, а не файла SQLite.

Как определяется диалект:
 * `postgres://`, `postgresql://` или форма ключ=значение libpq → PostgreSQL;
 * `mysql://`, вид `user:pass@tcp(...)` или `user:pass@unix(...)` → MySQL;
 * иначе — путь к файлу SQLite.

[deploy-db]: ../deployment/redis.md
[postgres-ha]: ../deployment/sql.md#переключение-primary
