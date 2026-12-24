package sqldb

// Схемы таблиц по диалектам. Раскладка своя: совместимость по хранилищу с
// оригиналом не поддерживается (site/content/docs/architecture/README.md §2.2, ADR-0001). Таблицы
// counters, messages и channel_index повторяют драйвер sqlite составом и
// смыслом колонок; реестр channel_activity (ADR-0036) есть только здесь.
// Различаются типы и способ объявить вторичный индекс: CREATE INDEX IF NOT
// EXISTS в MySQL не существует, а внутри CREATE TABLE индекс объявить можно.
//
// tenant входит в первичный ключ каждой таблицы хранилища и меток присутствия:
// изоляция арендаторов буквальная (FR-43). mid хранится 26 десятичными
// цифрами текстом, а не 13 байтами: в этом виде он читаем в inspect, а
// лексикографическое сравнение совпадает и с хронологическим порядком, и с
// порядком байтов (FR-27). На нём держатся выборка «строго после курсора» и
// диапазонные удаления сборщика мусора. Отсюда ascii_bin у MySQL и COLLATE "C"
// у PostgreSQL: сравнение идёт по байтам, а не по правилам локали.
//
// Текстовые колонки MySQL сравниваются по utf8mb4_0900_bin: по байтам и без
// дополнения пробелами. При сравнении по умолчанию (utf8mb4_0900_ai_ci)
// арендаторы Portal и portal, café и cafe делили бы счётчик, историю и строку
// таблицы арендаторов, а utf8mb4_bin дополняет пробелами и склеил бы «a» и
// «a ». Нужен MySQL 8.0.19 или новее, в том числе Percona Server 8.0: это
// сравнение появилось в 8.0.17, а псевдоним новой строки в записи партии — в
// 8.0.19 (ADR-0040, site/content/docs/deployment/sql.md). У PostgreSQL сравнение на
// равенство по байтам и так.
//
// Длина 190 у идентификаторов арендатора и процесса — предел индексируемой
// строки utf8mb4 в InnoDB: четыре байта на символ, 767 байт на колонку
// префиксного индекса.
//
// Все выражения — CREATE ... IF NOT EXISTS: DDL у MySQL не транзакционный, и
// шаг миграции, оборванный посередине, повторяется целиком (ADR-0034). До тега
// 1.0.0 правки схемы идут в первый шаг: версия 1 — схема на теге.

// mysqlTable — хвост CREATE TABLE у MySQL: движок и сравнение по байтам.
const mysqlTable = ` ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`

// Таблица версий схемы: компонент — строкой, а не таблицей, потому что у
// хранилища, присутствия и арендаторов база бывает общей.
const (
	mysqlVersionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
		component VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		version   INT NOT NULL,
		PRIMARY KEY (component)
	)` + mysqlTable

	postgresVersionSchema = `CREATE TABLE IF NOT EXISTS schema_version (
		component TEXT    NOT NULL PRIMARY KEY,
		version   INTEGER NOT NULL
	)`
)

var mysqlStoreSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   VARCHAR(190) NOT NULL,
		last_sec BIGINT       NOT NULL,
		counter  BIGINT       NOT NULL,
		PRIMARY KEY (tenant)
	)` + mysqlTable,

	// LONGBLOB, а не MEDIUMBLOB: limits.max_payload допускает до 16 МиБ, а в
	// колонке лежит сообщение целиком, с mid, сроком и отправителем, и у
	// MEDIUMBLOB (16 МиБ без байта) сообщение у самого потолка не поместилось
	// бы. Выбор ничего не стоит: значение хранится по фактической длине, а
	// префикс длины у LONGBLOB больше на один байт.
	`CREATE TABLE IF NOT EXISTS messages (
		tenant     VARCHAR(190) NOT NULL,
		mid        CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		body       LONGBLOB     NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, mid),
		KEY messages_expires_at (expires_at)
	)` + mysqlTable,

	// public отделяет публичное пространство идентификаторов от приватного
	// (см. push.Store): одни и те же 16 байт дают в них разные ключи. Порядок
	// колонок первичного ключа задан под запрос докачки: равенство по трём
	// первым, диапазон по mid. Индекс по mid нужен сборщику мусора: удаление
	// ссылок старше message_ttl не знает ни арендатора, ни канала, и без
	// индекса шло бы полным проходом по таблице, а у InnoDB ещё и с
	// блокировками каждой прочитанной записи (ADR-0036).
	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  VARCHAR(190) NOT NULL,
		public  TINYINT      NOT NULL,
		channel CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		mid     CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid),
		KEY channel_index_mid (mid)
	)` + mysqlTable,

	// channel_activity — реестр индексов каналов для сборщика мусора: mid
	// последней записи в канал. Индекс канала, молчащего дольше channel_ttl,
	// находится по нему индексом по last_mid, а не группировкой всей
	// channel_index (ADR-0036).
	`CREATE TABLE IF NOT EXISTS channel_activity (
		tenant   VARCHAR(190) NOT NULL,
		public   TINYINT      NOT NULL,
		channel  CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		last_mid CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY (tenant, public, channel),
		KEY channel_activity_last_mid (last_mid)
	)` + mysqlTable,
}

var postgresStoreSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   TEXT   NOT NULL PRIMARY KEY,
		last_sec BIGINT NOT NULL,
		counter  BIGINT NOT NULL
	)`,

	`CREATE TABLE IF NOT EXISTS messages (
		tenant     TEXT   NOT NULL,
		mid        TEXT   COLLATE "C" NOT NULL,
		body       BYTEA  NOT NULL,
		expires_at BIGINT NOT NULL,
		PRIMARY KEY (tenant, mid)
	)`,

	`CREATE INDEX IF NOT EXISTS messages_expires_at ON messages (expires_at)`,

	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  TEXT     NOT NULL,
		public  SMALLINT NOT NULL,
		channel TEXT     NOT NULL,
		mid     TEXT     COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid)
	)`,

	`CREATE INDEX IF NOT EXISTS channel_index_mid ON channel_index (mid)`,

	`CREATE TABLE IF NOT EXISTS channel_activity (
		tenant   TEXT     NOT NULL,
		public   SMALLINT NOT NULL,
		channel  TEXT     NOT NULL,
		last_mid TEXT     COLLATE "C" NOT NULL,
		PRIMARY KEY (tenant, public, channel)
	)`,

	`CREATE INDEX IF NOT EXISTS channel_activity_last_mid ON channel_activity (last_mid)`,
}

// Метки присутствия: kind различает приватную и публичную части канала — это
// два ключа одной метки, а не два канала. Срок хранится в наносекундах и
// принадлежит часам драйвера: у SQL нет TTL ключа, поэтому «жива ли метка»
// решает сравнение со сроком, а протухшие строки вычищает уборка на записи
// (site/content/docs/architecture/state.md §3).
var mysqlPresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     VARCHAR(190) NOT NULL,
		kind       CHAR(1)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		channel    CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, kind, channel),
		KEY presence_marks_expires_at (expires_at)
	)` + mysqlTable,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   VARCHAR(190) NOT NULL,
		at    BIGINT       NOT NULL,
		stats MEDIUMTEXT   NOT NULL,
		PRIMARY KEY (uid)
	)` + mysqlTable,
}

var postgresPresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     TEXT   NOT NULL,
		kind       TEXT   NOT NULL,
		channel    TEXT   NOT NULL,
		expires_at BIGINT NOT NULL,
		PRIMARY KEY (tenant, kind, channel)
	)`,

	`CREATE INDEX IF NOT EXISTS presence_marks_expires_at ON presence_marks (expires_at)`,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   TEXT   NOT NULL PRIMARY KEY,
		at    BIGINT NOT NULL,
		stats TEXT   NOT NULL
	)`,
}

var sqlitePresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     TEXT    NOT NULL,
		kind       TEXT    NOT NULL,
		channel    TEXT    NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (tenant, kind, channel)
	) STRICT`,

	`CREATE INDEX IF NOT EXISTS presence_marks_expires_at ON presence_marks (expires_at)`,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   TEXT    NOT NULL PRIMARY KEY,
		at    INTEGER NOT NULL,
		stats TEXT    NOT NULL
	) STRICT`,
}

// Таблица арендаторов повторяет схему из site/content/docs/configuration/params.md колонка в
// колонку: её правят руками, и вид у неё во всех диалектах обязан быть один.
// Ключ подписи назван sign_key потому, что key — зарезервированное слово в
// MySQL; enabled — целое, а не булево, чтобы вставка руками писалась одинаково
// на всех трёх диалектах. Колонки защиты публикации (ADR-0075) — правкой
// первого шага, как и всё до тега 1.0.0 (ADR-0034).
var mysqlTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id             VARCHAR(190)  NOT NULL,
		name           VARCHAR(255)  NOT NULL DEFAULT '',
		sign_key       VARCHAR(255)  NOT NULL,
		algo           VARCHAR(32)   NOT NULL DEFAULT '',
		hosts          VARCHAR(1000) NOT NULL DEFAULT '',
		client_id      VARCHAR(190)  NOT NULL DEFAULT '',
		enabled        TINYINT       NOT NULL DEFAULT 1,
		publish_auth   VARCHAR(255)  NOT NULL DEFAULT '',
		publish_secret VARCHAR(255)  NOT NULL DEFAULT '',
		PRIMARY KEY (id)
	)` + mysqlTable,
}

var postgresTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id             TEXT     NOT NULL PRIMARY KEY,
		name           TEXT     NOT NULL DEFAULT '',
		sign_key       TEXT     NOT NULL,
		algo           TEXT     NOT NULL DEFAULT '',
		hosts          TEXT     NOT NULL DEFAULT '',
		client_id      TEXT     NOT NULL DEFAULT '',
		enabled        SMALLINT NOT NULL DEFAULT 1,
		publish_auth   TEXT     NOT NULL DEFAULT '',
		publish_secret TEXT     NOT NULL DEFAULT ''
	)`,
}
