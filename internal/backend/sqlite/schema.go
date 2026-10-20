package sqlite

// Компоненты схемы — группы таблиц со своей версией в schema_version.
const (
	componentStore   = "store"
	componentTenants = "tenants"
)

// storeSteps — миграции порта Store: шаг i переводит схему из версии i в i+1
// (ADR-0034). До тега 1.0.0 шаг один: версия 1 — схема на теге.
var storeSteps = [][]string{storeSchema}

// storeSchema — схема порта Store. Раскладка своя, а не перенесённая из Redis
// (docs/architecture.md §2.2): совместимость с оригиналом по хранилищу
// сознательно не поддерживается (ADR-0001).
//
// Три таблицы отвечают трём сущностям оригинала: counters — атомарной выдаче
// mid (server:messagecounter плюс защита от перевода часов, ADR-0002),
// messages — телам (message:<id> с SETEX), channel_index — спискам ссылок
// (channel:messages: и pubchannel:messages: как ZSET). tenant входит в
// первичный ключ каждой таблицы: изоляция арендаторов буквальная (FR-43).
//
// mid хранится 26 десятичными цифрами текстом, а не 13 байтами: в этом виде
// он читаем в inspect, а лексикографическое сравнение TEXT совпадает и с
// хронологическим порядком, и с порядком байтов (FR-27) — на нём держатся
// выборка «строго после курсора» и диапазонные удаления сборщика мусора.
var storeSchema = []string{
	`CREATE TABLE IF NOT EXISTS counters (
		tenant   TEXT    NOT NULL PRIMARY KEY,
		last_sec INTEGER NOT NULL,
		counter  INTEGER NOT NULL
	) STRICT`,

	`CREATE TABLE IF NOT EXISTS messages (
		tenant     TEXT    NOT NULL,
		mid        TEXT    NOT NULL,
		body       BLOB    NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (tenant, mid)
	) STRICT`,

	// Индекс по сроку жизни нужен единственному запросу — удалению протухших
	// тел сборщиком мусора; без него проход GC читал бы таблицу целиком.
	`CREATE INDEX IF NOT EXISTS messages_expires_at ON messages (expires_at)`,

	// public отделяет публичное пространство идентификаторов от приватного:
	// одни и те же 16 байт в них — разные ключи, как channel:messages: и
	// pubchannel:messages: в оригинале. Порядок колонок первичного ключа задан
	// под запрос докачки: равенство по трём первым, диапазон по mid.
	`CREATE TABLE IF NOT EXISTS channel_index (
		tenant  TEXT    NOT NULL,
		public  INTEGER NOT NULL,
		channel TEXT    NOT NULL,
		mid     TEXT    NOT NULL,
		PRIMARY KEY (tenant, public, channel, mid)
	) STRICT`,

	// Индекс по mid нужен сборщику мусора: ссылки старше message_ttl он
	// удаляет порциями диапазоном по mid, и без индекса каждая порция
	// просматривала бы таблицу целиком.
	`CREATE INDEX IF NOT EXISTS channel_index_mid ON channel_index (mid)`,
}
