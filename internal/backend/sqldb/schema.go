package sqldb

// Схемы таблиц по диалектам. Раскладка своя, а не перенесённая из Redis
// оригинала (docs/architecture.md §2.2): совместимость с ним по хранилищу
// сознательно не поддерживается (ADR-0001). Состав таблиц и смысл колонок
// повторяют драйвер sqlite (шаг 4) — различаются только типы и способ объявить
// вторичный индекс, потому что CREATE INDEX IF NOT EXISTS в MySQL не
// существует, а внутри CREATE TABLE индекс объявить можно.
//
// tenant входит в первичный ключ каждой таблицы: изоляция арендаторов
// буквальная (FR-43). mid хранится 26 десятичными цифрами текстом, а не 13
// байтами: в этом виде он читаем в inspect, а лексикографическое сравнение
// совпадает и с хронологическим порядком, и с порядком байтов (FR-27) — на нём
// держатся выборка «строго после курсора» и диапазонные удаления сборщика
// мусора. Отсюда же ascii_bin у MySQL и COLLATE "C" у PostgreSQL: сравнение
// обязано идти по байтам, а не по правилам локали.
//
// Длина 190 у идентификаторов арендатора и процесса — предел индексируемой
// строки utf8mb4 в InnoDB: четыре байта на символ, 767 байт на колонку
// префиксного индекса.

var mysqlStoreSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   VARCHAR(190) NOT NULL,
		last_sec BIGINT       NOT NULL,
		counter  BIGINT       NOT NULL,
		PRIMARY KEY (tenant)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	// MEDIUMBLOB, а не BLOB: у BLOB потолок 65 535 байт, а limits.max_payload
	// по умолчанию 1 048 576 (FR-33) — сообщение обрезалось бы на записи.
	`CREATE TABLE IF NOT EXISTS messages (
		tenant     VARCHAR(190) NOT NULL,
		mid        CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		body       MEDIUMBLOB   NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, mid),
		KEY messages_expires_at (expires_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	// public отделяет публичное пространство идентификаторов от приватного:
	// одни и те же 16 байт в них — разные ключи, как channel:messages: и
	// pubchannel:messages: в оригинале. Порядок колонок первичного ключа задан
	// под запрос докачки: равенство по трём первым, диапазон по mid.
	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  VARCHAR(190) NOT NULL,
		public  TINYINT      NOT NULL,
		channel CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		mid     CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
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
}

// Метки присутствия: kind различает приватную и публичную части канала — это
// два ключа одной метки, а не два канала. Срок хранится в наносекундах и
// принадлежит часам драйвера: у SQL нет TTL ключа вовсе, поэтому «жива ли
// метка» решает сравнение со сроком, а протухшие строки вычищает уборка на
// записи (docs/architecture.md §3).
var mysqlPresenceSchema = []string{
	`CREATE TABLE IF NOT EXISTS presence_marks (
		tenant     VARCHAR(190) NOT NULL,
		kind       CHAR(1)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		channel    CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		expires_at BIGINT       NOT NULL,
		PRIMARY KEY (tenant, kind, channel),
		KEY presence_marks_expires_at (expires_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS presence_processes (
		uid   VARCHAR(190) NOT NULL,
		at    BIGINT       NOT NULL,
		stats MEDIUMTEXT   NOT NULL,
		PRIMARY KEY (uid)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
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

// Таблица арендаторов повторяет схему из docs/configuration.md §5 колонка в
// колонку: её правят руками, и вид у неё во всех диалектах обязан быть один.
// Ключ подписи назван sign_key потому, что key — зарезервированное слово в
// MySQL; enabled — целое, а не булево, чтобы вставка руками писалась одинаково
// на всех трёх диалектах.
var mysqlTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id        VARCHAR(190)  NOT NULL,
		name      VARCHAR(255)  NOT NULL DEFAULT '',
		sign_key  VARCHAR(255)  NOT NULL,
		algo      VARCHAR(32)   NOT NULL DEFAULT '',
		hosts     VARCHAR(1000) NOT NULL DEFAULT '',
		client_id VARCHAR(190)  NOT NULL DEFAULT '',
		enabled   TINYINT       NOT NULL DEFAULT 1,
		PRIMARY KEY (id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
}

var postgresTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id        TEXT     NOT NULL PRIMARY KEY,
		name      TEXT     NOT NULL DEFAULT '',
		sign_key  TEXT     NOT NULL,
		algo      TEXT     NOT NULL DEFAULT '',
		hosts     TEXT     NOT NULL DEFAULT '',
		client_id TEXT     NOT NULL DEFAULT '',
		enabled   SMALLINT NOT NULL DEFAULT 1
	)`,
}
