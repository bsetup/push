package redis

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Раскладка ключей под Redis Cluster (ADR-0082): каждая команда и каждый
// скрипт драйвера трогает ключи одного слота. Слот здесь считается так же,
// как его считает Redis Cluster, — без сервера: мутант раскладки убивается
// обычным прогоном, без тега backends.

// keySlot — слот ключа по спецификации Redis Cluster: CRC16 (XMODEM) хеш-тега
// — части между первой «{» и первой «}» после неё, если она не пуста, —
// иначе всего ключа, по модулю 16384.
func keySlot(key string) int {
	if open := strings.IndexByte(key, '{'); open >= 0 {
		if size := strings.IndexByte(key[open+1:], '}'); size > 0 {
			key = key[open+1 : open+1+size]
		}
	}
	var crc uint16
	for i := range len(key) {
		crc ^= uint16(key[i]) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return int(crc) % 16384
}

// Вспомогательный keySlot сверен с примерами спецификации Redis Cluster:
// CRC16 строки «123456789» — 0x31C3, ключи с одним тегом — в одном слоте,
// пустой тег и «}» без «{» тегом не служат.
func TestKeySlotFollowsRedisClusterSpec(t *testing.T) {
	assert.Equalf(t, 0x31C3, keySlot("123456789"), "CRC16 XMODEM вектора спецификации")
	assert.Equalf(t, keySlot("user1000"), keySlot("{user1000}.following"), "слот ключа с тегом — слот тега")
	assert.Equalf(t, keySlot("{user1000}.following"), keySlot("{user1000}.followers"), "один тег — один слот")
	assert.Equalf(t, keySlot("bar"), keySlot("foo{bar}{zap}"), "тег — до первой «}» после первой «{»")
	assert.Equalf(t, keySlot("{bar"), keySlot("foo{{bar}}zap"), "тег ключа foo{{bar}}zap — «{bar»")
	assert.NotEqualf(t, keySlot("bar"), keySlot("foo{}{bar}"), "пустой тег не уступает следующему")
}

// layoutStore — хранилище без клиента: раскладке ключей и аргументам скрипта
// партии сервер не нужен.
func layoutStore() *Store {
	return &Store{
		prefix: defaultKeyPrefix, pool: newPool(0, 0),
		messageTTL: time.Hour, channelTTL: 2 * time.Hour, messageTTLSeconds: 3600,
		now: time.Now, midSecond: func() int64 { return serverClock },
	}
}

// Все ключи партии — счётчик, оба реестра сборщика мусора, метка вызова,
// индексы каналов и тела, чьи имена складывает скрипт, — в слоте арендатора:
// Redis Cluster исполняет скрипт только над ключами одного слота (CROSSSLOT).
// Слот у каждого арендатора свой, а не общий у всех: тег — сам арендатор.
func TestBatchKeysShareTenantSlot(t *testing.T) {
	st := layoutStore()
	first := channel.Ref{Private: parseID(t, "aa000000000000000000000000000001")}
	both := channel.Ref{
		Private: parseID(t, "bb000000000000000000000000000002"), HasPublic: true,
		Public: parseID(t, "cc000000000000000000000000000003"),
	}
	drafts := []push.Draft{
		{Message: &pb.OutgoingMessage{Body: "первое", Expiry: 60}, Rcpt: []channel.Ref{first, both}},
		{Message: &pb.OutgoingMessage{Body: "второе", Expiry: 60}, Rcpt: []channel.Ref{both}},
	}

	for _, tenant := range []string{"portal-a", "портал.б_2"} {
		keys, args, err := st.commitArgs(tenant, drafts)
		require.NoErrorf(t, err, "аргументы партии арендатора %q обязаны собираться", tenant)

		want := keySlot("{" + tenant + "}")
		require.Lenf(t, keys, 7, "счётчик, два реестра, метка вызова и три индекса: %q", keys)
		for _, key := range keys {
			assert.Equalf(t, want, keySlot(key), "ключ %q партии арендатора %q — в слоте арендатора", key, tenant)
		}
		bodyStart, ok := args[3].(string)
		require.Truef(t, ok, "начало ключа тела — строка: %#v", args[3])
		body := bodyStart + "17000000000000000000000001"
		assert.Equalf(t, want, keySlot(body), "тело %q, имя которого складывает скрипт, — в слоте арендатора", body)
		assert.Equalf(t, st.bodyKey(tenant, "17000000000000000000000001"), body,
			"скрипт складывает имя тела так же, как его читает докачка")
	}

	a, _, err := st.commitArgs("portal-a", drafts)
	require.NoError(t, err)
	b, _, err := st.commitArgs("portal-b", drafts)
	require.NoError(t, err)
	assert.NotEqualf(t, a[1], b[1], "реестр тел сборщика мусора — у каждого арендатора свой")
	assert.NotEqualf(t, a[2], b[2], "реестр индексов сборщика мусора — у каждого арендатора свой")
}

// Ключи чтения хранилища и меток присутствия — в слоте арендатора: докачка
// читает тела одним MGET, метки — одним MGET (Online). Служебные ключи — в
// своих слотах: реестр процессов (SMEMBERS и MGET записей), поток шины.
func TestReadAndServiceKeysShareTheirSlots(t *testing.T) {
	st := layoutStore()
	p := &Presence{prefix: defaultKeyPrefix}
	id := parseID(t, "aa000000000000000000000000000001")
	ref := channel.Ref{Private: id, HasPublic: true, Public: parseID(t, "bb000000000000000000000000000002")}

	tenant := "portal-a"
	want := keySlot("{" + tenant + "}")
	for _, key := range append([]string{
		st.counterKey(tenant), st.bodyKey(tenant, "17000000000000000000000001"),
		st.indexKey(tenant, indexKey{id: id}), st.indexKey(tenant, indexKey{public: true, id: id}),
	}, p.markKeys(tenant, ref)...) {
		assert.Equalf(t, want, keySlot(key), "ключ %q арендатора %q — в слоте арендатора", key, tenant)
	}

	assert.Equalf(t, keySlot(processIndexKey(defaultKeyPrefix)), keySlot(p.processKey("host-1-84213-9f2c7a1b")),
		"индекс процессов и запись процесса — в одном слоте")
	assert.Equalf(t, keySlot("{proc}"), keySlot(processIndexKey(defaultKeyPrefix)), "реестр процессов — тег {proc}")
	assert.Equalf(t, keySlot("{bus}"), keySlot(busStream(defaultKeyPrefix)), "поток шины — тег {bus}")
}

// Арендатор с именем служебного тега — proc или bus — делит слот со
// служебными ключами, но не совпадает ни с одним из них: за тегом арендатора
// идут только его суффиксы (keys.go), а записи процессов — за «uid:». Даже uid,
// похожий на суффикс арендатора, ключа арендатора не задевает.
func TestTenantKeysNeverMatchServiceKeys(t *testing.T) {
	st := layoutStore()
	p := &Presence{prefix: defaultKeyPrefix}
	id := parseID(t, "aa000000000000000000000000000001")
	ref := channel.Ref{Private: id, HasPublic: true, Public: id}
	service := map[string]bool{processIndexKey(defaultKeyPrefix): true, busStream(defaultKeyPrefix): true}
	for _, uid := range []string{"mid", "msg:1", "gc:msg", "online:p:x", "host-1-84213-9f2c7a1b"} {
		service[p.processKey(uid)] = true
	}

	for _, tenant := range []string{"proc", "bus", "gc", "uid"} {
		keys := []string{
			st.counterKey(tenant), st.bodyKey(tenant, "mid"), st.bodyKey(tenant, "1"),
			st.indexKey(tenant, indexKey{id: id}), st.indexKey(tenant, indexKey{public: true, id: id}),
			st.bodyRegistryKey(tenant), st.channelRegistryKey(tenant), st.callKey(tenant, "token"),
		}
		keys = append(keys, p.markKeys(tenant, ref)...)
		for _, key := range keys {
			assert.Falsef(t, service[key], "ключ %q арендатора %q совпал со служебным", key, tenant)
			assert.Falsef(t, strings.HasPrefix(key, defaultKeyPrefix+":{proc}:uid:"),
				"ключ %q арендатора %q похож на запись процесса", key, tenant)
		}
	}
}
