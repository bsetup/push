package channel

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Векторы схем №3–№5 посчитаны той же формулой, что в скриптах стенда
// оригинала (схема №3 подтверждена живым стендом через
// binary_mode.py; №4 и №5 не имеют потребителя и сверяются только формулой —
// docs/compatibility.md §3.3).
const (
	// HMAC-SHA1(labKey, "public:"+labPub) — схема №3, публичный получатель.
	labSigPublic = "b74f186ccb14886970ad6289649f679d10726e72"
	// HMAC-SHA1(labKey, labBody) — схема №4, тело запроса как есть.
	labBody    = `{"module_id":"im","command":"ping","params":{"n":1}}`
	labSigBody = "43d38131bc5db4c4ed1ae3a10fc94aba6558c8fd"
	// HMAC-SHA1(labKey, labQuery) — схема №5, значение CHANNEL_ID до разбора.
	labSigQuery = "1b960e174d6dec38681b134519b478bac7575abd"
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
// query. Потребителя у схемы нет (cloudMode не реализован), но реализованы
// обязаны быть все пять (FR-05).
func TestVerifyBody(t *testing.T) {
	v := labVerifier(t)

	assert.Truef(t, v.VerifyBody([]byte(labBody), labSigBody), "верная подпись тела обязана сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody+" "), labSigBody), "изменённое тело не должно сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody), "не-hex"), "подпись, не являющаяся hex, не должна сходиться")
	assert.Falsef(t, v.VerifyBody([]byte(labBody), ""), "пустая подпись не должна сходиться")
}

// Схема №5: подписывается значение query-параметра CHANNEL_ID целиком, как
// строка, до разбора на элементы — включая точки и подписи внутри.
func TestVerifyQuery(t *testing.T) {
	v := labVerifier(t)

	assert.Truef(t, v.VerifyQuery(labQuery(), labSigQuery), "верная подпись значения CHANNEL_ID обязана сходиться")
	assert.Falsef(t, v.VerifyQuery(labPriv, labSigQuery), "подпись другой строки не должна сходиться")
	assert.Falsef(t, v.VerifyQuery(labQuery(), labSigBody), "подпись другой схемы не должна сходиться")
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
