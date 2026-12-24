package tenant

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Векторы рассчитаны openssl независимо от Go и совпадают с hash_hmac PHP.
const (
	cloudKeyA    = "cloud-key-of-portal-a.0123456789abcdef"
	cloudKeyB    = "cloud-key-of-portal-b.0123456789abcdef"
	cloudClientA = "6f1ed002ab5595859014ebf0951522d9"
	cloudClientB = "0b4e7a0e5fe84ad35fb5f95b9ceeac79"

	cloudTestKey = "test-key-of-load-stand.0123456789abcdef"

	// Тело «Проверки системы»: main 26.1000, classes/general/site_checker.php:1477.
	checkerBody = "5d41402abc4b2a76b9719d911017c592"

	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigBodyA = "02cbaa4a57516e429d983b9a303170fa42dfb1dd"
	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigBodyB = "2b9c963694ea7902de31adf1b988c794c9263a706a6145a6637425f7effb6e00"
	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigBodyBySHA1OfB = "28c9c6b330fe1e489e7b25af8dd2136c4adad5c9"
	// printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac test-key-of-load-stand.0123456789abcdef
	sigBodyByTestKey = "74997d2f1f0e706c9a9638804b5ae254745bfc38"
	// printf '' | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigEmptyA = "b33a6d720b6c8bc23baee3c0a4e63ba3418561b3"
	// printf '' | openssl dgst -sha256 -hmac cloud-key-of-portal-b.0123456789abcdef
	sigEmptyB = "9cb8d92f01b4ed5fa0c62f7a2a0bc9d50033e0cf16be7c9c3d9360ac03547f2c"
	// printf %s a/b:c | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigQueryA = "d849731831063828c43fa9a12c8796e1a6e78c40"
	// printf %s a%2Fb%3Ac | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	sigEncodedQueryA = "8e285761090dfa396bf0f5b29a279850938d1093"
)

func cloudUnion(t *testing.T) (a, b *Tenant) {
	t.Helper()
	r := NewRegistry(Default{CloudMode: true, Algo: "sha1", TestKey: cloudTestKey}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: cloudKeyA, ClientID: cloudClientA, Enabled: true},
		{ID: "b", Key: cloudKeyB, Algo: "sha256", ClientID: cloudClientB, Enabled: true},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "облачные арендаторы загружаются")
	var err error
	a, err = r.Resolve(t.Context(), Selector{ClientID: cloudClientA})
	require.NoErrorf(t, err, "облачный арендатор a находится по clientId")
	b, err = r.Resolve(t.Context(), Selector{ClientID: cloudClientB})
	require.NoErrorf(t, err, "облачный арендатор b находится по clientId")
	return a, b
}

func refusalReason(t *testing.T, err error) RefusalReason {
	t.Helper()
	if err == nil {
		return ""
	}
	require.ErrorIsf(t, err, ErrPublishUnauthorized, "отказ подписи — 4026: %v", err)
	var refusal PublishRefusal
	require.ErrorAsf(t, err, &refusal, "причину достаёт один errors.As: %v", err)
	return refusal.Reason
}

func TestAuthorizePublisherChecksSignatureOfCloudTenant(t *testing.T) {
	a, b := cloudUnion(t)
	for _, c := range []struct {
		name   string
		tenant *Tenant
		creds  Credentials
		want   RefusalReason
	}{
		{name: "POST без подписи", tenant: a, want: ReasonNoSignature},
		{name: "POST с пустой подписью", tenant: a, creds: Credentials{Signature: ""}, want: ReasonNoSignature},
		{name: "POST, подпись верного формата", tenant: a, creds: Credentials{Signature: sigBodyA}},
		{name: "POST, sha256 верного формата", tenant: b, creds: Credentials{Signature: sigBodyB}},
		{
			name: "верхний регистр", tenant: a, creds: Credentials{Signature: strings.ToUpper(sigBodyA)},
			want: ReasonMalformedSignature,
		},
		{
			name: "длина sha1 у арендатора sha256", tenant: b, creds: Credentials{Signature: sigBodyBySHA1OfB},
			want: ReasonMalformedSignature,
		},
		{
			name: "длина sha256 у арендатора sha1", tenant: a, creds: Credentials{Signature: sigBodyB},
			want: ReasonMalformedSignature,
		},
		{
			name: "не hex", tenant: a, creds: Credentials{Signature: strings.Repeat("z", 40)},
			want: ReasonMalformedSignature,
		},
		{
			name: "Basic вместо подписи", tenant: a, creds: Credentials{User: "a", Password: Secret(cloudKeyA)},
			want: ReasonNoSignature,
		},
		{name: "GET, схема №5 над раскодированным CHANNEL_ID", tenant: a, creds: query(sigQueryA, "a/b:c")},
		{
			name: "GET, подпись закодированной записи", tenant: a, creds: query(sigEncodedQueryA, "a/b:c"),
			want: ReasonWrongSignature,
		},
		{name: "GET без CHANNEL_ID — подписана пустая строка", tenant: a, creds: query(sigEmptyA, "")},
		{name: "GET без CHANNEL_ID, sha256", tenant: b, creds: query(sigEmptyB, "")},
		{name: "GET, подпись тела вместо CHANNEL_ID", tenant: a, creds: query(sigBodyA, "a/b:c"), want: ReasonWrongSignature},
		{name: "GET без подписи", tenant: a, creds: query("", "a/b:c"), want: ReasonNoSignature},
		{
			name: "GET, верхний регистр верной подписи", tenant: a, creds: query(strings.ToUpper(sigQueryA), "a/b:c"),
			want: ReasonMalformedSignature,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := refusalReason(t, AuthorizePublisher(c.tenant, c.creds))

			assert.Equalf(t, c.want, got, "причина отказа: %+v", c.creds)
		})
	}
}

func query(signature, channelID string) Credentials {
	return Credentials{Signature: signature, SignsChannelID: true, ChannelID: channelID}
}

func TestVerifyPublicationChecksBodyOfCloudTenant(t *testing.T) {
	a, b := cloudUnion(t)
	for _, c := range []struct {
		name      string
		tenant    *Tenant
		signature string
		body      string
		want      RefusalReason
	}{
		{name: "текст «Проверки системы», sha1", tenant: a, signature: sigBodyA, body: checkerBody},
		{name: "текст «Проверки системы», sha256", tenant: b, signature: sigBodyB, body: checkerBody},
		{name: "пустое тело, sha1", tenant: a, signature: sigEmptyA},
		{name: "пустое тело, sha256", tenant: b, signature: sigEmptyB},
		{name: "тело изменено", tenant: a, signature: sigBodyA, body: checkerBody + " ", want: ReasonWrongSignature},
		{name: "подпись соседа", tenant: a, signature: sigBodyBySHA1OfB, body: checkerBody, want: ReasonWrongSignature},
		{name: "подпись пустого тела у непустого", tenant: a, signature: sigEmptyA, body: checkerBody, want: ReasonWrongSignature},
		{
			name: "подпись схемы №5 вместо тела", tenant: a, signature: sigQueryA, body: checkerBody,
			want: ReasonWrongSignature,
		},
		{
			name: "верхний регистр верной подписи", tenant: a, signature: strings.ToUpper(sigBodyA), body: checkerBody,
			want: ReasonWrongSignature,
		},
		{name: "без подписи", tenant: a, body: checkerBody, want: ReasonWrongSignature},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := refusalReason(t, VerifyPublication(c.tenant, c.signature, []byte(c.body)))

			assert.Equalf(t, c.want, got, "причина отказа подписи тела %q", c.signature)
		})
	}
}

func TestPublicationSignatureRefusesTestKey(t *testing.T) {
	a, _ := cloudUnion(t)

	err := VerifyPublication(a, sigBodyByTestKey, []byte(checkerBody))

	assert.Equalf(t, ReasonWrongSignature, refusalReason(t, err), "подпись тела диагностическим ключом: %v", err)
	assert.Truef(t, a.Verifier().Diagnostic(cloudChannelSignedByTestKey),
		"подпись канала тем же диагностическим ключом принимается (FR-53)")
}

// Канал подписан диагностическим ключом (схема №1).
const cloudChannelSignedByTestKey = checkerBody + "." + sigBodyByTestKey

func TestVerifyPublicationIgnoresSignatureInNormalMode(t *testing.T) {
	r := basicUnion(t)
	for _, id := range []string{"client-a", "client-b"} {
		found, err := r.Resolve(t.Context(), Selector{ClientID: id})
		require.NoErrorf(t, err, "арендатор %q находится", id)

		for _, sig := range []string{"", "мусор", sigBodyA} {
			require.NoErrorf(t, VerifyPublication(found, sig, []byte(checkerBody)),
				"арендатор %q обычного режима подпись %q не проверяет", found.ID, sig)
		}
	}
	found, err := r.Resolve(t.Context(), Selector{ClientID: "client-b"})
	require.NoErrorf(t, err, "network-арендатор находится")
	assert.NoErrorf(t, AuthorizePublisher(found, Credentials{Signature: "мусор", SignsChannelID: true}),
		"network-арендатор подписи не требует и мусорной не отвергает")
}

func TestAuthorizePublisherChecksCloudSignatureBeforeMode(t *testing.T) {
	a, _ := cloudUnion(t)
	for _, mode := range []string{config.PublishAuthNetwork, config.PublishAuthBasic, "unknown"} {
		misplaced := *a
		misplaced.PublishAuth = mode

		err := AuthorizePublisher(&misplaced, Credentials{User: "a", Password: "пароль"})

		assert.Equalf(t, ReasonNoSignature, refusalReason(t, err),
			"облачный арендатор со способом %q проверяется подписью: %v", mode, err)
	}
}
