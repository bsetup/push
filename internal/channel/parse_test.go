package channel

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Векторы сняты со стенда оригинала (конфиг подписчика и smoke.py —
// 22/22 на живом bx-push-server 3.1.0). Ключ —
// байты строки конфига как есть, без hex-декодирования (FR-04): буква «l»
// в нём не случайна — hex-декодирование такого ключа невозможно в принципе.
const (
	labKey  = "labkey0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000labkey"
	labPriv = "53579c023fc34a1fe22cb57a74ef5ae7" // md5("felix-1"), как в smoke.py
	labPub  = "625100dadf08dad52ef5d8f1ada64dbf" // md5(labPriv) — выдумка тестового клиента, сервер связь не проверяет

	// HMAC-SHA1(labKey, labPriv) — схема №1, подписка на приватный канал.
	labSigPriv = "d5aeff98208394a49fcbaef451332ad69f92bcb9"
	// HMAC-SHA1(labKey, labPriv+":"+labPub) — схема №2, пара private:public.
	labSigPair = "23f8687b03928f1fdf697954c8f40d692d5d31e1"
)

func labVerifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier("sha1", []byte(labKey))
	require.NoErrorf(t, err, "sha1 — алгоритм по умолчанию, конструктор обязан его принимать")
	return v
}

// Грамматика CHANNEL_ID и схемы подписи №1 и №2 (docs/compatibility.md §3.1,
// §3.3). Правила, которые здесь закреплены: верхний регистр отвергается, а не
// нормализуется (FR-02); ошибка любого элемента отбрасывает весь список —
// частичного успеха нет (FR-03, код 4010); подпись пары private:public
// обязательна всегда, даже на доверенном маршруте (FR-06); подпись приватного
// канала без пары на доверенном маршруте не проверяется вовсе — даже если
// прислана (поведение оригинала воспроизводится, а не чинится).
func TestParseChannelID(t *testing.T) {
	valid := []struct {
		name   string
		raw    string
		verify bool
		want   int // ожидаемое число каналов
	}{
		{"приватный без подписи на доверенном маршруте", labPriv, false, 1},
		{"приватный с верной подписью при verify", labPriv + "." + labSigPriv, true, 1},
		{"приватный с мусорной подписью без verify: подпись игнорируется", labPriv + "." + strings.Repeat("0", 40), false, 1},
		{"пара с верной подписью без verify", labPriv + ":" + labPub + "." + labSigPair, false, 1},
		{"пара с верной подписью при verify", labPriv + ":" + labPub + "." + labSigPair, true, 1},
		{"список из двух каналов", labPriv + "." + labSigPriv + "/" + labPriv + ":" + labPub + "." + labSigPair, true, 2},
		{"подпись минимальной длины 32 принимается грамматикой", labPriv + "." + strings.Repeat("0", 32), false, 1},
		{"подпись максимальной длины 128 принимается грамматикой", labPriv + "." + strings.Repeat("0", 128), false, 1},
	}
	for _, tc := range valid {
		t.Run("валидный/"+tc.name, func(t *testing.T) {
			refs, err := labVerifier(t).ParseChannelID(tc.raw, tc.verify)
			require.NoErrorf(t, err, "CHANNEL_ID %q (verify=%v) обязан разбираться", tc.raw, tc.verify)
			assert.Lenf(t, refs, tc.want, "число каналов в списке")
		})
	}

	invalid := []struct {
		name   string
		raw    string
		verify bool
	}{
		{"пустая строка", "", false},
		{"короткий идентификатор", "deadbeef", false},
		{"верхний регистр в privateId", strings.ToUpper(labPriv), false},
		{"верхний регистр в подписи", labPriv + "." + strings.ToUpper(labSigPriv), true},
		{"приватный без подписи при verify", labPriv, true},
		{"приватный с неверной подписью при verify", labPriv + "." + strings.Repeat("0", 40), true},
		{"приватный с подписью пары вместо своей", labPriv + "." + labSigPair, true},
		{"пара без подписи даже без verify", labPriv + ":" + labPub, false},
		{"пара без подписи при verify", labPriv + ":" + labPub, true},
		{"пара с неверной подписью без verify", labPriv + ":" + labPub + "." + strings.Repeat("0", 40), false},
		{"пара с подписью приватного вместо пары", labPriv + ":" + labPub + "." + labSigPriv, false},
		{"обрыв второго элемента отбрасывает весь список", labPriv + ":" + labPub + "." + labSigPair + "/deadbeef", false},
		{
			"неверная подпись второго элемента отбрасывает весь список",
			labPriv + "." + labSigPriv + "/" + labPriv + "." + strings.Repeat("0", 40),
			true,
		},
		{"хвостовой разделитель", labPriv + "." + labSigPriv + "/", true},
		{"пустая публичная часть", labPriv + ":", false},
		{"пустая подпись после точки", labPriv + ".", false},
		{"подпись короче 32", labPriv + "." + strings.Repeat("0", 31), false},
		{"подпись длиннее 128", labPriv + "." + strings.Repeat("0", 129), false},
	}
	for _, tc := range invalid {
		t.Run("невалидный/"+tc.name, func(t *testing.T) {
			_, err := labVerifier(t).ParseChannelID(tc.raw, tc.verify)
			require.Errorf(t, err, "CHANNEL_ID %q (verify=%v) обязан отвергаться целиком", tc.raw, tc.verify)
			assert.ErrorIsf(t, err, ErrWrongChannelID,
				"любой отказ разбора — это ErrWrongChannelID (протокольный код 4010)")
		})
	}
}

// Разбор обязан возвращать байты каналов, а не только их количество: Store и
// hub работают с Ref, и потеря публичной части сломала бы трансляцию
// публичных каналов в приватные.
func TestParseChannelIDReturnsDecodedRefs(t *testing.T) {
	refs, err := labVerifier(t).ParseChannelID(labPriv+":"+labPub+"."+labSigPair, true)
	require.NoError(t, err)
	require.Len(t, refs, 1)

	assert.Equalf(t, labPriv, refs[0].Private.Hex(), "приватная часть после разбора")
	require.Truef(t, refs[0].HasPublic, "публичная часть пары обязана сохраниться")
	assert.Equalf(t, labPub, refs[0].Public.Hex(), "публичная часть после разбора")

	solo, err := labVerifier(t).ParseChannelID(labPriv, false)
	require.NoError(t, err)
	require.Len(t, solo, 1)
	assert.Falsef(t, solo[0].HasPublic, "у одиночного приватного канала нет публичной части")
}

// Порядок каналов в списке сохраняется: ответы channelStats обязаны идти в
// порядке запроса (docs/compatibility.md §7.2).
func TestParseChannelIDKeepsOrder(t *testing.T) {
	other := "00000000000000000000000000000000"
	refs, err := labVerifier(t).ParseChannelID(labPriv+"/"+other, false)
	require.NoError(t, err)
	require.Len(t, refs, 2)

	assert.Equalf(t, labPriv, refs[0].Private.Hex(), "первый канал списка")
	assert.Equalf(t, other, refs[1].Private.Hex(), "второй канал списка")
}

// testKeySig — подпись схемы №1 диагностическим ключом (FR-53): HMAC-SHA1 от
// ASCII-записи идентификатора канала на ключе testKey. Считается тестом
// независимо от Verifier — иначе он проверял бы реализацию самой собой.
func testKeySig(t *testing.T, key, data string) string {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(data))
	return hex.EncodeToString(mac.Sum(nil))
}

// Диагностический ключ принимается наравне с ключом арендатора (FR-53,
// docs/configuration.md §5): подписанный им CHANNEL_ID проходит проверку, а
// сам факт такой подписи виден отдельно — по нему подавляется журналирование
// отказа по размеру тела.
func TestDiagnosticKeyIsAcceptedAlongsideTenantKey(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	v := labVerifier(t).WithTestKey([]byte(diagKey))
	signed := labPriv + "." + testKeySig(t, diagKey, labPriv)

	refs, err := v.ParseChannelID(signed, true)

	require.NoErrorf(t, err, "подпись диагностическим ключом обязана приниматься наравне с ключом арендатора")
	require.Lenf(t, refs, 1, "разбор обязан вернуть один канал")
	assert.Truef(t, v.Diagnostic(signed), "подпись диагностическим ключом обязана помечать запрос диагностическим")
}

// Обычная подпись арендатора диагностической не считается: пометка обязана
// различать боевой трафик и стенд, иначе она бессмысленна.
func TestTenantSignatureIsNotDiagnostic(t *testing.T) {
	v := labVerifier(t).WithTestKey([]byte("диагностический ключ стенда"))
	signed := labPriv + "." + labSigPriv

	refs, err := v.ParseChannelID(signed, true)

	require.NoErrorf(t, err, "подпись арендатора обязана приниматься")
	require.Lenf(t, refs, 1, "разбор обязан вернуть один канал")
	assert.Falsef(t, v.Diagnostic(signed), "боевая подпись диагностической не является")
}

// Без заданного диагностического ключа он не принимается вовсе: пустой
// security.test_key означает выключенный механизм, а не ключ из пустой строки.
func TestDiagnosticKeyDisabledWhenNotConfigured(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	v := labVerifier(t)
	signed := labPriv + "." + testKeySig(t, diagKey, labPriv)

	_, err := v.ParseChannelID(signed, true)

	require.Errorf(t, err, "без заданного диагностического ключа его подпись сходиться не должна")
	assert.Falsef(t, v.Diagnostic(signed), "выключенный механизм не помечает ничего")
	assert.Falsef(t, v.Diagnostic(labPriv+"."+labSigPriv), "выключенный механизм не помечает и боевую подпись")
}

// Пара private:public подписывается тем же диагностическим ключом: её подпись
// проверяется всегда, вне зависимости от маршрута (FR-06), и стенду нужен тот
// же путь, что и боевому клиенту.
func TestDiagnosticKeySignsChannelPair(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	v := labVerifier(t).WithTestKey([]byte(diagKey))
	pair := labPriv + ":" + labPub + "." + testKeySig(t, diagKey, labPriv+":"+labPub)

	refs, err := v.ParseChannelID(pair, false)

	require.NoErrorf(t, err, "пара, подписанная диагностическим ключом, обязана приниматься")
	require.Lenf(t, refs, 1, "разбор обязан вернуть один канал")
	assert.Truef(t, v.Diagnostic(pair), "подпись пары диагностическим ключом тоже помечает запрос")
}

// Без диагностического ключа подпись, посчитанная на пустом ключе, не
// сходится: «ключа нет» не значит «ключ — пустая строка», иначе HMAC от
// пустого ключа, который посчитает кто угодно, открывал бы любой канал. Аудит
// П11-02: мутант, убиравший эту проверку, выживал.
func TestEmptyKeySignatureIsNeverAccepted(t *testing.T) {
	mac := hmac.New(sha1.New, nil)
	mac.Write([]byte(labPriv))
	emptyKeySig := hex.EncodeToString(mac.Sum(nil))

	_, err := labVerifier(t).ParseChannelID(labPriv+"."+emptyKeySig, true)

	assert.ErrorIsf(t, err, ErrWrongChannelID, "подпись пустым ключом не должна сходиться при выключенном test_key")
}

// Включённый диагностический ключ добавляет одну верную подпись, а не
// открывает любые: чужая подпись по-прежнему отвергается. Аудит П11-02:
// мутант «test_key задан — подпись верна» выживал.
func TestForeignSignatureIsRejectedWithTestKeyConfigured(t *testing.T) {
	v := labVerifier(t).WithTestKey([]byte("диагностический ключ стенда"))

	_, err := v.ParseChannelID(labPriv+"."+strings.Repeat("0", 40), true)

	assert.ErrorIsf(t, err, ErrWrongChannelID, "включённый test_key не должен открывать произвольные подписи")
}

// Пометка диагностического запроса смотрит на CHANNEL_ID, который разбор ещё
// мог не пропустить: элемент вне грамматики пропускается, а не роняет
// обработчик. Аудит П11-12: мутант условия разбора доходил до паники.
func TestDiagnosticSkipsUngrammaticalElement(t *testing.T) {
	v := labVerifier(t).WithTestKey([]byte("диагностический ключ стенда"))

	assert.NotPanicsf(t, func() { v.Diagnostic("мусор/" + labPriv) },
		"пометка не должна падать на элементе вне грамматики")
	assert.Falsef(t, v.Diagnostic("мусор/"+labPriv), "элемент вне грамматики диагностическим не делает ничего")
}
