package transport

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

// Облачный режим (FR-61, ADR-0076): портал называет себя clientId — хешем
// лицензии — и подписывает публикацию параметром signature= ключом и
// алгоритмом арендатора. Векторы посчитаны вне Go: php на машине разработки
// нет, openssl считает тот же hash_hmac; команда — у каждой константы.
const (
	cloudKeyA    = "cloud-key-of-portal-a.0123456789abcdef"
	cloudClientA = "6f1ed002ab5595859014ebf0951522d9"
	cloudClientB = "0b4e7a0e5fe84ad35fb5f95b9ceeac79"

	// checkerBody — тело «Проверки системы»: md5 случайного числа
	// (site_checker.php:1477), CHANNEL_ID — канал без подписи.
	checkerBody = "5d41402abc4b2a76b9719d911017c592"

	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigCheckerA = "02cbaa4a57516e429d983b9a303170fa42dfb1dd"
	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigCheckerB = "2b9c963694ea7902de31adf1b988c794c9263a706a6145a6637425f7effb6e00"
	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac test-key-of-load-stand.0123456789abcdef
	sigCheckerByTestKey = "74997d2f1f0e706c9a9638804b5ae254745bfc38"
	// printf '' | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigEmptyA = "b33a6d720b6c8bc23baee3c0a4e63ba3418561b3"

	// protoPublishA — кадр RequestBatch: incomingMessages, одно сообщение
	// {"n":1} с expiry 3600 в приватный канал chanPrivate.
	protoPublishA = "0a260a240a220a140a10aa00000000000000000000000000000110011a077b226e223a317d20901c"
	// printf %s $protoPublishA | xxd -r -p | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigProtoPublishA = "6a0dcc480fa677ece4b8b48e26e579fce07570e4"
	// printf %s $protoPublishA | xxd -r -p | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigProtoPublishB = "31a82de2b6647a6cb371f796648834dc7b9ca8f87bf42c2bd364073bd158141c"

	// protoStats — кадр RequestBatch: channelStats приватного канала chanPrivate.
	protoStats = "0a1812160a140a10aa0000000000000000000000000000011001"
	// printf %s $protoStats | xxd -r -p | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigProtoStatsA = "180380ec983fc99169bf349f5abe53332ceaa618"
	// printf %s $protoStats | xxd -r -p | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigProtoStatsB = "66392271712f02682b16b3de9304bf9c720b064dc6d38f43a11955f435b1c145"

	// Схема №5 над CHANNEL_ID = chanPrivate — она же подпись канала схемой №1:
	//   printf %s aa000000000000000000000000000001 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigChannelA = "51d87a79b64b8e121cb940f69f0e42effc8291ad"
	//   printf %s aa000000000000000000000000000001 | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigChannelB = "7e2bff28fcf4bf7203f82428b7c0ddd6636839122e6cf82d681e94c570c4389e"
	// Схема №5 над раскодированным CHANNEL_ID=a%2Fb%3Ac и над его записью:
	//   printf %s a/b:c | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigDecodedQueryA = "d849731831063828c43fa9a12c8796e1a6e78c40"
	//   printf %s a%2Fb%3Ac | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigEncodedQueryA = "8e285761090dfa396bf0f5b29a279850938d1093"
)

// cloudPortals — облачные арендаторы: portal-a (sha1) и portal-b (sha256), у
// каждого clientId — хеш лицензии; Host portal-b.example — только у portal-b.
const cloudPortals = `
[[tenant]]
id = "portal-a"
key = "` + cloudKeyA + `"
client_id = "` + cloudClientA + `"
[[tenant]]
id = "portal-b"
key = "cloud-key-of-portal-b.0123456789abcdef"
algo = "sha256"
client_id = "` + cloudClientB + `"
hosts = ["portal-b.example"]
`

// cloudProcess — облачный процесс тем же путём, каким его собирает сервер:
// конфигурацию разбирает config.Parse, и пути — корневые по умолчанию, —
// лимиты и арендаторы транспорт получает из неё. src дописывается после
// [server] и [store].
func cloudProcess(t testing.TB, src string) func(*tuning) {
	t.Helper()
	cfg, _, err := config.Parse([]byte("[server]\ncloud_mode = true\n[store]\ndriver = \"memory\"\n"+src),
		func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "облачная конфигурация обязана приниматься")
	return func(o *tuning) {
		o.Paths, o.Limits = cfg.Paths, cfg.Limits
		reg := tenant.FromConfig(cfg)
		require.NoErrorf(t, reg.Reload(t.Context()), "облачные арендаторы обязаны загружаться")
		o.Tenants = reg
	}
}

// cloudText — текстовая публикация, как её шлёт CPullChannel::Send облачного
// портала: clientId, CHANNEL_ID без подписи канала, затем signature
// (Config::getPublishUrl, pull_channel.php:671-676).
func cloudText(t *testing.T, prefix, clientID, signature string) *http.Request {
	t.Helper()
	r := post(t, prefix+"/pub/?clientId="+clientID+"&CHANNEL_ID="+chanPrivate+"&signature="+signature, checkerBody)
	r.Header.Set("Message-Expiry", "3600")
	return r
}

// cloudProto — бинарная публикация ProtobufTransport облачного портала:
// clientId, binaryMode, hostname, затем signature (protobuftransport.php:28-42).
// frame — кадр hex-записью.
func cloudProto(t *testing.T, prefix, clientID, signature, frame string) *http.Request {
	t.Helper()
	raw, err := hex.DecodeString(frame)
	require.NoErrorf(t, err, "кадр теста — hex")
	return post(t, prefix+"/pub/?clientId="+clientID+"&binaryMode=true&hostname=portal.example&signature="+signature,
		string(raw))
}

// cloudStats — GET /pub/ облачного режима: схема №5 над CHANNEL_ID.
func cloudStats(t *testing.T, clientID, channelID, signature string) *http.Request {
	t.Helper()
	return get(t, "/pub/?clientId="+clientID+"&CHANNEL_ID="+channelID+"&signature="+signature)
}

// Текстовый POST «Проверки системы» (site_checker.php:1586 → CPullChannel::Send):
// CHANNEL_ID без подписи канала, md5 в теле, подпись тела алгоритмом
// арендатора — 200 и запись в историю своего арендатора, у соседа пусто.
func TestCloudTextPublicationLikeSiteChecker(t *testing.T) {
	for _, c := range []struct{ name, clientID, signature, other string }{
		{"sha1", cloudClientA, sigCheckerA, cloudClientB},
		{"sha256", cloudClientB, sigCheckerB, cloudClientA},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFullHarness(t, cloudProcess(t, cloudPortals))

			resp := h.do(cloudText(t, "", c.clientID, c.signature))

			require.Equalf(t, http.StatusOK, resp.StatusCode, "подписанная публикация принимается, тело: %q", body(t, resp))
			assert.Truef(t, h.stored(t, c.clientID), "публикация дошла до своего арендатора")
			assert.Falsef(t, h.stored(t, c.other), "соседний арендатор публикации не получил")
		})
	}
}

// Бинарный POST ProtobufTransport — incomingMessages и channelStats
// getOnlineChannels — с подписью тела алгоритмом арендатора принимается:
// публикация записана, на channelStats ответ — кадр ResponseBatch.
func TestCloudProtobufPublicationAndChannelStats(t *testing.T) {
	for _, c := range []struct{ name, clientID, sigPublish, sigStats string }{
		{"sha1", cloudClientA, sigProtoPublishA, sigProtoStatsA},
		{"sha256", cloudClientB, sigProtoPublishB, sigProtoStatsB},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFullHarness(t, cloudProcess(t, cloudPortals))

			resp := h.do(cloudProto(t, "", c.clientID, c.sigPublish, protoPublishA))
			require.Equalf(t, http.StatusOK, resp.StatusCode, "подписанная публикация принимается, тело: %q", body(t, resp))
			assert.Truef(t, h.stored(t, c.clientID), "публикация дошла до своего арендатора")

			resp = h.do(cloudProto(t, "", c.clientID, c.sigStats, protoStats))
			raw := body(t, resp)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "channelStats с подписью отвечает, тело: %q", raw)
			batch := &pb.ResponseBatch{}
			require.NoErrorf(t, protocol.DecodeFrame([]byte(raw), batch), "ответ channelStats — кадр ResponseBatch")
			require.Lenf(t, batch.GetResponses(), 1, "один ответ на одну команду")
			assert.NotNilf(t, batch.GetResponses()[0].GetChannelStats(), "ответ — channelStats")
		})
	}
}

// Схема №5 подписывает раскодированный CHANNEL_ID до разбора на каналы:
// подпись над «a/b:c» проходит защиту (и дальше — 4017, канала такого нет),
// подпись над записью «a%2Fb%3Ac» — 4026; отсутствующий CHANNEL_ID подписан
// пустой строкой; настоящий канал — ответ присутствия.
func TestCloudChannelStatsSignsDecodedChannelID(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))
	for _, c := range []struct {
		name, channelID, signature, want string
	}{
		{"раскодированное значение", "a%2Fb%3Ac", sigDecodedQueryA, "4017: No channels found."},
		{"запись в query", "a%2Fb%3Ac", sigEncodedQueryA, bodyWrongSignature},
		{"канал портала", chanPrivate, sigChannelA, `{"infos":[]}`},
		{"подпись канала ключом соседа", chanPrivate, sigChannelB, bodyWrongSignature},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equalf(t, c.want, body(t, h.do(cloudStats(t, cloudClientA, c.channelID, c.signature))),
				"ответ GET /pub/ с CHANNEL_ID=%s", c.channelID)
		})
	}
	resp := h.do(get(t, "/pub/?clientId="+cloudClientA+"&signature="+sigEmptyA))
	assert.Equalf(t, "4017: No channels found.", body(t, resp), "без CHANNEL_ID подписана пустая строка")
}

// cloudForm — форма публикации portal-a: запрос с хвостом query sig и две
// подписи формы — верная и посчитанная security.test_key.
type cloudForm struct {
	build            func(t *testing.T, sig string) *http.Request
	valid, byTestKey string
}

func cloudForms() map[string]cloudForm {
	return map[string]cloudForm{
		"текст": {func(t *testing.T, sig string) *http.Request {
			r := post(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate+sig, checkerBody)
			r.Header.Set("Message-Expiry", "3600")
			return r
		}, sigCheckerA, sigCheckerByTestKey},
		"protobuf": {func(t *testing.T, sig string) *http.Request {
			raw, err := hex.DecodeString(protoPublishA)
			require.NoErrorf(t, err, "кадр теста — hex")
			return post(t, "/pub/?clientId="+cloudClientA+"&binaryMode=true&hostname=portal.example"+sig, string(raw))
		}, sigProtoPublishA, sigProtoByTestKey},
		"GET": {func(t *testing.T, sig string) *http.Request {
			return get(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate+sig)
		}, sigChannelA, sigChannelByTestKey},
	}
}

// Подписи security.test_key — тело protobuf и CHANNEL_ID:
//
//	printf %s $protoPublishA | xxd -r -p | openssl dgst -sha1 -hmac test-key-of-load-stand.0123456789abcdef
//	printf %s aa000000000000000000000000000001 | openssl dgst -sha1 -hmac test-key-of-load-stand.0123456789abcdef
const (
	sigProtoByTestKey   = "e39d870b2342d8263d95c321f8fa962ff4cb040d"
	sigChannelByTestKey = "e86585defec3b418aa7977921f5d0169c91d2507"
)

// cloudRefusal — хвост query с подписью и ожидаемая причина 4026.
type cloudRefusal struct {
	name   string
	sig    string
	reason tenant.RefusalReason
}

func cloudRefusals(f cloudForm) []cloudRefusal {
	return []cloudRefusal{
		{"без подписи", "", tenant.ReasonNoSignature},
		{"пустая подпись", "&signature=", tenant.ReasonNoSignature},
		{"верхний регистр верной подписи", "&signature=" + strings.ToUpper(f.valid), tenant.ReasonMalformedSignature},
		{"подпись верной длины другого алгоритма", "&signature=" + sigCheckerB, tenant.ReasonMalformedSignature},
		{"дубль: первым мусор", "&signature=zz&signature=" + f.valid, tenant.ReasonMalformedSignature},
		{"подпись security.test_key", "&signature=" + f.byTestKey, tenant.ReasonWrongSignature},
		{"неверный HMAC верного формата", "&signature=" + strings.Repeat("0", 40), tenant.ReasonWrongSignature},
	}
}

// Каждая форма публикации без верной подписи получает 4026: ничего не
// публикуется и не отдаётся; отказ считается один раз — с арендатором и
// причиной, — одной записью, и не попадает в счётчик отвергнутых публикаций.
// Формат — до тела, HMAC тела — после чтения тела, у GET схема №5 — до тела.
func TestCloudPublicationRefusesWrongSignature(t *testing.T) {
	withTestKey := cloudPortals + "[security]\ntest_key = \"test-key-of-load-stand.0123456789abcdef\"\n"
	for name, form := range cloudForms() {
		for _, c := range cloudRefusals(form) {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				spy := &metricsSpy{}
				h := newFullHarness(t, cloudProcess(t, withTestKey), withMetrics(spy))

				resp := h.do(form.build(t, c.sig))

				assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "отказ подписи — HTTP 400")
				assert.Equalf(t, bodyWrongSignature, body(t, resp), "тело отказа — код и текст контракта")
				assert.Falsef(t, h.stored(t, cloudClientA), "в portal-a ничего не опубликовано")
				assert.Equalf(t, []authRefusal{{"portal-a", string(c.reason)}}, spy.publishAuthRefusals(),
					"отказ 4026 считается один раз — с арендатором и причиной")
				assert.Equalf(t, 1, h.logs.count(msgPublishAuthRefused), "одна запись об отказе, лог: %v", h.logs.all())
				assert.Emptyf(t, spy.publicationRefusals(), "отказ подписи не попадает в счётчик отвергнутых публикаций")
			})
		}
		t.Run(name+"/верная подпись", func(t *testing.T) {
			h := newFullHarness(t, cloudProcess(t, withTestKey))

			resp := h.do(form.build(t, "&signature="+form.valid))

			assert.Equalf(t, http.StatusOK, resp.StatusCode, "верная подпись проходит, тело: %q", body(t, resp))
		})
	}
}

// Из повторов signature= берётся первый, как у URLSearchParams.get: верная
// подпись первой проходит, сколько бы мусора ни шло следом.
func TestCloudPublicationTakesFirstSignature(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))
	r := cloudText(t, "", cloudClientA, sigCheckerA+"&signature=zz")

	resp := h.do(r)

	require.Equalf(t, http.StatusOK, resp.StatusCode, "первая подпись верна, тело: %q", body(t, resp))
	assert.Truef(t, h.stored(t, cloudClientA), "публикация записана")
}

// Authorization в облачном режиме не учитывается (ADR-0076, п. 5): ни как
// селектор, ни как доказательство — посторонний Basic не мешает подписанной
// публикации, а без подписи не заменяет её.
func TestCloudPublicationIgnoresAuthorization(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))

	signed := cloudText(t, "", cloudClientA, sigCheckerA)
	signed.Header.Set("Authorization", basicAuth("portal-b", cloudKeyA))
	resp := h.do(signed)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "Basic не мешает подписанной публикации, тело: %q", body(t, resp))

	unsigned := post(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate, checkerBody)
	unsigned.Header.Set("Authorization", basicAuth("portal-a", cloudKeyA))
	assert.Equalf(t, bodyWrongSignature, body(t, h.do(unsigned)), "Basic не заменяет подпись")
}

// Предъявленный clientId обязан совпасть и при единственном облачном
// арендаторе — 4036, как у оригинала, где лицензия обязательна; публикация
// без clientId обслуживается единственным.
func TestCloudSingleTenantRefusesForeignClientID(t *testing.T) {
	single := "[[tenant]]\nid = \"portal-a\"\nkey = \"" + cloudKeyA + "\"\nclient_id = \"" + cloudClientA + "\"\n"
	h := newFullHarness(t, cloudProcess(t, single))

	assert.Equalf(t, bodyWrongClientID, body(t, h.do(cloudText(t, "", cloudClientB, sigCheckerA))),
		"чужой clientId при единственном арендаторе — 4036")
	assert.Equalf(t, bodyWrongClientID, body(t, h.do(get(t, "/subws/?CHANNEL_ID="+chanPrivate+"."+sigChannelA+
		"&clientId="+cloudClientB))), "подписка с чужим clientId — 4036")

	r := post(t, "/pub/?CHANNEL_ID="+chanPrivate+"&signature="+sigCheckerA, checkerBody)
	r.Header.Set("Message-Expiry", "3600")
	require.Equalf(t, http.StatusOK, status(t, h.do(r)), "без clientId публикацию обслуживает единственный")
	assert.Truef(t, h.stored(t, ""), "публикация записана единственному арендатору")
}

// Подпись тела сверяется до подтверждения приёма и у пустого тела: пустое
// тело с подписью пустой строки принимается (публиковать нечего), с чужой —
// 4026, а не 200.
func TestCloudEmptyBodyIsSignedToo(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))

	ok := h.do(post(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate+"&signature="+sigEmptyA, ""))
	assert.Equalf(t, http.StatusOK, status(t, ok), "пустое тело с подписью пустой строки принимается")

	refused := h.do(post(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate+"&signature="+sigCheckerA, ""))
	assert.Equalf(t, bodyWrongSignature, body(t, refused), "пустое тело с подписью непустого — 4026")
}

// brokenFrame — кадр, который protobuf не разбирает: поле 1 объявляет 255
// байт, а их нет.
//
//	printf %s 0aff | xxd -r -p | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
const (
	brokenFrame      = "0aff"
	sigBrokenFrameA  = "50f83044d1d0ba3d5d0faa4cbef23fecbc73dd8b"
	bodyWrongRequest = "4013: Wrong Request Data."
)

// Подпись кадра сверяется до разбора (ADR-0076, п. 6): неразбираемый кадр с
// неверной подписью — 4026, а не 4013; с верной — 4013 разбора.
func TestCloudBodySignatureIsCheckedBeforeDecoding(t *testing.T) {
	h := newFullHarness(t, cloudProcess(t, cloudPortals))

	wrong := h.do(cloudProto(t, "", cloudClientA, sigEmptyA, brokenFrame))
	assert.Equalf(t, bodyWrongSignature, body(t, wrong), "подпись — раньше разбора кадра")

	signed := h.do(cloudProto(t, "", cloudClientA, sigBrokenFrameA, brokenFrame))
	assert.Equalf(t, bodyWrongRequest, body(t, signed), "подписанный неразбираемый кадр — 4013 разбора")
}

// Отказы до ограничителя частоты — подписи нет, не тот формат — корзину пары
// (арендатор, источник) не тратят; неверный HMAC верного формата приходит
// после чтения тела, после 4029, и корзину тратит (ADR-0075, п. 11) —
// остаточный риск: за общим источником чужие неверные подписи выбирают корзину
// портала.
func TestCloudWrongBodySignatureSpendsBucket(t *testing.T) {
	at := time.Unix(1785874935, 0)
	limited := cloudPortals + "[limits]\nrate_limit_enabled = true\nrate_limit_pub_rps = 1\nrate_limit_pub_burst = 1\n"
	frozen := func(o *tuning) { o.Now = func() time.Time { return at } }
	unsigned := func(t *testing.T, sig string) *http.Request {
		return post(t, "/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+chanPrivate+sig, checkerBody)
	}

	spared := newFullHarness(t, cloudProcess(t, limited), frozen)
	for _, sig := range []string{"", "&signature=", "&signature=" + strings.ToUpper(sigCheckerA), "&signature=" + sigCheckerB} {
		require.Equalf(t, bodyWrongSignature, body(t, spared.do(unsigned(t, sig))), "отказ до тела: %q", sig)
	}
	assert.Equalf(t, http.StatusOK, status(t, spared.do(cloudText(t, "", cloudClientA, sigCheckerA))),
		"отказы до тела корзину не тратят: верная публикация проходит")

	spent := newFullHarness(t, cloudProcess(t, limited), frozen)
	require.Equalf(t, bodyWrongSignature, body(t, spent.do(cloudText(t, "", cloudClientA, strings.Repeat("0", 40)))),
		"неверный HMAC тела — 4026")
	assert.Equalf(t, "4029: Too many connections", body(t, spent.do(cloudText(t, "", cloudClientA, sigCheckerA))),
		"неверный HMAC верного формата корзину потратил")
}
