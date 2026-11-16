package channel

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Векторы схем №3–№5. Схема №3 подтверждена живым стендом через
// binary_mode.py; №4 и №5 сверяются формулой модуля pull — hash_hmac над
// сырыми байтами (docs/compatibility.md §3.3). Шестнадцатеричные константы
// посчитаны вне Go: php на машине разработки нет, команда openssl даёт тот же
// hash_hmac и стоит у каждой константы.
const (
	// HMAC-SHA1(labKey, "public:"+labPub) — схема №3, публичный получатель.
	labSigPublic = "b74f186ccb14886970ad6289649f679d10726e72"
	// HMAC-SHA1(labKey, labBody) — схема №4, тело запроса как есть:
	//   printf %s "$BODY" | openssl dgst -sha1 -hmac "$KEY"
	labBody    = `{"module_id":"im","command":"ping","params":{"n":1}}`
	labSigBody = "43d38131bc5db4c4ed1ae3a10fc94aba6558c8fd"
	// HMAC-SHA256(labKey, labBody):
	//   printf %s "$BODY" | openssl dgst -sha256 -hmac "$KEY"
	labSigBody256 = "e6a2b023585abd2ceefb3f676631c250d69d8a3d936b4a448414a42d87360315"
	// HMAC-SHA1(labKey, labQuery()) — схема №5, значение CHANNEL_ID до разбора:
	//   printf %s "$CHANNEL_ID" | openssl dgst -sha1 -hmac "$KEY"
	labSigQuery = "1b960e174d6dec38681b134519b478bac7575abd"
	// HMAC-SHA256(labKey, labQuery()):
	//   printf %s "$CHANNEL_ID" | openssl dgst -sha256 -hmac "$KEY"
	labSigQuery256 = "b7b4093e7b4cd4dcf940e2e72851d61f9c7267b682c1125135a9eba20c69e9aa"
	// HMAC-SHA1("диагностический ключ стенда", labBody) — тело, подписанное
	// security.test_key:
	//   printf %s "$BODY" | openssl dgst -sha1 -hmac 'диагностический ключ стенда'
	labSigBodyByTestKey = "a2b47101b3c841cb2dbae9f8ea86db1ebf9c4dff"
	// HMAC-SHA1(labKey, "") — схема №5 без CHANNEL_ID, пустая строка:
	//   printf '' | openssl dgst -sha1 -hmac "$KEY"
	labSigEmpty = "9ff414ed049dc409dfbc405ca599a1b106b7f7f3"
)

func labQuery() string { return labPriv + ":" + labPub + "." + labSigPair }

func rawSig(t *testing.T, sigHex string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(sigHex)
	require.NoError(t, err)
	return raw
}

// Схема №3: подписывается ASCII-строка "public:"+hex(id), подпись приходит
// сырыми байтами из protobuf, а не hex-строкой (docs/compatibility.md §3.4).
func TestVerifyPublicReceiver(t *testing.T) {
	v := labVerifier(t)
	parsed, err := ParseID(labPub)
	require.NoError(t, err)
	pub := parsed.Bytes()

	assert.Truef(t, v.VerifyPublicReceiver(pub, rawSig(t, labSigPublic)),
		"верная подпись публичного получателя обязана сходиться")

	tampered := rawSig(t, labSigPublic)
	tampered[0] ^= 0xff
	assert.Falsef(t, v.VerifyPublicReceiver(pub, tampered), "испорченная подпись не должна сходиться")
	assert.Falsef(t, v.VerifyPublicReceiver(pub, nil), "отсутствующая подпись не должна сходиться")
	assert.Falsef(t, v.VerifyPublicReceiver(pub, rawSig(t, labSigPair)),
		"подпись другой схемы (пары) не должна подходить публичному получателю")
}

// Схема №4: подписываются сырые байты тела запроса, подпись — hex-строка из
// query. Потребитель — подпись публикации облачного режима (ADR-0076, п. 6), и
// проверка строгая: подпись записана так, как её пишет hash_hmac, — строчными
// hex-цифрами длины дайджеста, — и сверена только с ключом арендатора.
func TestVerifyBody(t *testing.T) {
	v := labVerifier(t)

	assert.Truef(t, v.VerifyBody([]byte(labBody), labSigBody), "верная подпись тела обязана сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody+" "), labSigBody), "изменённое тело не должно сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody), "не-hex"), "подпись, не являющаяся hex, не должна сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody), ""), "пустая подпись не должна сходиться")
	assert.Falsef(t, v.VerifyBody(nil, labSigEmpty+"00"), "лишний байт подписи пустого тела не сходится")
	assert.Truef(t, v.VerifyBody(nil, labSigEmpty), "пустое тело подписывается, как любое другое")
}

// Схема №5: подписывается значение query-параметра CHANNEL_ID целиком, как
// строка, до разбора на элементы — включая точки и подписи внутри; у
// отсутствующего параметра — пустая строка.
func TestVerifyQuery(t *testing.T) {
	v := labVerifier(t)

	assert.Truef(t, v.VerifyQuery(labQuery(), labSigQuery), "верная подпись значения CHANNEL_ID обязана сходиться")
	assert.Falsef(t, v.VerifyQuery(labPriv, labSigQuery), "подпись другой строки не должна сходиться")
	assert.Falsef(t, v.VerifyQuery(labQuery(), labSigBody), "подпись другой схемы не должна сходиться")
	assert.Truef(t, v.VerifyQuery("", labSigEmpty), "отсутствующий CHANNEL_ID подписывается как пустая строка")
}

// Схемы №4 и №5 — алгоритмом арендатора, а не только sha1, как у оригинала с
// его ^[a-f0-9]{40}$ (ADR-0076): подпись sha256 сходится на sha256 и не
// сходится на sha1, где её длина — не длина дайджеста.
func TestPublicationSchemesFollowTenantAlgorithm(t *testing.T) {
	v256, err := NewVerifier("sha256", []byte(labKey))
	require.NoErrorf(t, err, "sha256 — допустимый алгоритм")

	assert.Truef(t, v256.VerifyBody([]byte(labBody), labSigBody256), "подпись тела sha256 сходится на sha256")
	assert.Truef(t, v256.VerifyQuery(labQuery(), labSigQuery256), "подпись CHANNEL_ID sha256 сходится на sha256")
	assert.Falsef(t, labVerifier(t).VerifyBody([]byte(labBody), labSigBody256),
		"подпись sha256 не сходится на sha1")
	assert.Falsef(t, v256.VerifyBody([]byte(labBody), labSigBody), "подпись sha1 не сходится на sha256")
}

// Формат подписи публикации — ровно запись hash_hmac: строчные hex-цифры, два
// знака на байт дайджеста алгоритма. Верхний регистр верной подписи, подпись
// длины чужого алгоритма и не hex — не тот формат, и подпись с ними не
// сходится, даже когда байты после декодирования совпали бы.
func TestPublicationSignatureFormatIsStrict(t *testing.T) {
	v := labVerifier(t)
	v256, err := NewVerifier("sha256", []byte(labKey))
	require.NoErrorf(t, err, "sha256 — допустимый алгоритм")

	for name, c := range map[string]struct {
		v    *Verifier
		sig  string
		want bool
	}{
		"sha1, нижний регистр":             {v, labSigBody, true},
		"sha256, нижний регистр":           {v256, labSigBody256, true},
		"верхний регистр верной подписи":   {v, strings.ToUpper(labSigBody), false},
		"одна заглавная буква":             {v, "43D38131bc5db4c4ed1ae3a10fc94aba6558c8fd", false},
		"длина sha256 на sha1":             {v, labSigBody256, false},
		"длина sha1 на sha256":             {v256, labSigBody, false},
		"на знак короче":                   {v, labSigBody[:39], false},
		"на байт длиннее":                  {v, labSigBody + "00", false},
		"не hex верной длины":              {v, strings.Repeat("g", 40), false},
		"знак перед 0":                     {v, "/" + labSigBody[1:], false},
		"знак после 9":                     {v, ":" + labSigBody[1:], false},
		"знак перед a":                     {v, "`" + labSigBody[1:], false},
		"знак после f":                     {v, "g" + labSigBody[1:], false},
		"граничные цифры 0, 9, a и f":      {v, strings.Repeat("09af", 10), true},
		"пустая":                           {v, "", false},
		"пробел вместо последнего знака":   {v, labSigBody[:39] + " ", false},
		"нули верной длины — формат верен": {v, strings.Repeat("0", 40), true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equalf(t, c.want, c.v.SignatureWellFormed(c.sig), "формат подписи %q", c.sig)
		})
	}

	assert.Falsef(t, v.VerifyBody([]byte(labBody), strings.ToUpper(labSigBody)),
		"верная подпись в верхнем регистре не сходится: hash_hmac пишет строчными")
	assert.Falsef(t, v.VerifyQuery(labQuery(), strings.ToUpper(labSigQuery)),
		"верная подпись CHANNEL_ID в верхнем регистре не сходится")
}

// Диагностический ключ подпись публикации не проходит (ADR-0076, п. 6): он
// открывал бы публикацию в любого облачного арендатора. Подписи каналов он
// проходит по-прежнему (FR-53) — у того же проверяющего.
func TestPublicationSchemesIgnoreTestKey(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	v := labVerifier(t).WithTestKey([]byte(diagKey))

	assert.Falsef(t, v.VerifyBody([]byte(labBody), labSigBodyByTestKey),
		"подпись тела диагностическим ключом не сходится")
	assert.Falsef(t, v.VerifyQuery(labPriv, testKeySig(t, diagKey, labPriv)),
		"подпись CHANNEL_ID диагностическим ключом не сходится")
	assert.Truef(t, v.VerifyBody([]byte(labBody), labSigBody), "ключ арендатора сходится и при заданном test_key")

	_, err := v.ParseChannelID(labPriv+"."+testKeySig(t, diagKey, labPriv), true)
	assert.NoErrorf(t, err, "подпись канала диагностическим ключом принимается, как прежде (FR-53)")
}

// Алгоритм задаётся конфигом за арендатора (FR-04); длины подписей sha256/384/512
// укладываются в диапазон 32–128 hex-символов грамматики.
func TestVerifierAlgorithms(t *testing.T) {
	cases := map[string]string{
		"sha256": "504925725e53b920374bfd72ffaec80c6a90b71f3ff4062c5cadd8b067885ddf",
		"sha384": "ba9afe8c3da3887ff8b3bbcdc07212643745fae41c026183f07ee55a63b5c9746149aa9d103016543e30760642cafe69",
		"sha512": "e5a9f68223841787d0a9678c237e885b92ead9d55beb9da67b9a0c73fe9926956173ffae9c0b97f696ec4d83c7845d9b75397b9c8094538b9c9a68733bab127e",
	}
	for algo, sig := range cases {
		t.Run(algo, func(t *testing.T) {
			v, err := NewVerifier(algo, []byte(labKey))
			require.NoErrorf(t, err, "алгоритм %s объявлен допустимым в docs/configuration.md §5", algo)

			refs, err := v.ParseChannelID(labPriv+"."+sig, true)
			require.NoErrorf(t, err, "подпись %s обязана сходиться на своём алгоритме", algo)
			assert.Len(t, refs, 1)

			_, err = labVerifier(t).ParseChannelID(labPriv+"."+sig, true)
			assert.ErrorIsf(t, err, ErrWrongChannelID, "подпись %s не должна сходиться на sha1", algo)
		})
	}
}

func TestNewVerifierRejectsUnknownAlgo(t *testing.T) {
	for _, algo := range []string{"", "md5", "sha3-256", "SHA1"} {
		_, err := NewVerifier(algo, []byte(labKey))
		assert.Errorf(t, err, "алгоритм %q не входит в допустимые и обязан отвергаться", algo)
	}
}

// Главная ловушка портирования (FR-04): ключ, целиком состоящий из
// hex-символов, всё равно остаётся байтами строки — hex-декодирование ключа
// дало бы другой HMAC и молчаливую несовместимость с PHP-модулем.
func TestKeyIsUsedAsRawStringBytes(t *testing.T) {
	v, err := NewVerifier("sha1", []byte("aabbccdd"))
	require.NoError(t, err)

	const (
		sigKeyAsBytes   = "d3c2fffd0b76f2d57d9cccbb9fd6a002f9380f55" // HMAC-SHA1(key=ASCII "aabbccdd", labPriv)
		sigKeyHexDecode = "770be22b266a6d82686c483ba605eeef7bd94a32" // HMAC-SHA1(key=0xAA,0xBB,0xCC,0xDD, labPriv)
	)
	_, err = v.ParseChannelID(labPriv+"."+sigKeyAsBytes, true)
	require.NoErrorf(t, err, "подпись, посчитанная от байтов строки ключа, обязана сходиться")

	_, err = v.ParseChannelID(labPriv+"."+sigKeyHexDecode, true)
	assert.ErrorIsf(t, err, ErrWrongChannelID,
		"подпись от hex-декодированного ключа сходиться не должна — иначе реализация декодирует ключ")
}
