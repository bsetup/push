package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Секреты публикации случаев: из допустимых знаков, не короче
// minPublishSecretBytes и разные, чтобы правила обоих режимов проверялись по
// одному.
const (
	secretA = "publish-secret-of-portal-a.0123456789~abc"
	secretB = "publish-secret-of-portal-b.0123456789~abc"
)

// publishCase — набор арендаторов и ожидаемый отказ правил режима: пусто —
// набор принимается, иначе — подстрока отказа.
type publishCase struct {
	name    string
	testKey string
	tenants []Tenant
	want    string
}

// network и basic — арендаторы обычного режима с ключом полной длины.
func network(id string) Tenant {
	return Tenant{ID: id, Key: key32 + "-" + id, PublishAuth: PublishAuthNetwork, Enabled: true}
}

func basic(id, secret string) Tenant {
	return Tenant{ID: id, Key: key32 + "-" + id, PublishAuth: PublishAuthBasic, PublishSecret: secret, Enabled: true}
}

// with правит копию значения: арендатора, путей.
func with[T any](v T, edit func(*T)) T {
	edit(&v)
	return v
}

// checkPublishCases прогоняет случаи через CheckPublishAuth: отказ называет
// нарушение и не цитирует ни секрета публикации, ни ключа подписи (NFR-22).
func checkPublishCases(t *testing.T, cloudMode bool, cases []publishCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckPublishAuth(cloudMode, c.testKey, c.tenants)

			if c.want == "" {
				assert.NoErrorf(t, err, "набор арендаторов обязан приниматься: %v", err)
				return
			}
			require.Errorf(t, err, "набор арендаторов обязан отвергаться: %s", c.want)
			assert.Containsf(t, err.Error(), c.want, "отказ называет нарушение: %v", err)
			for _, tn := range c.tenants {
				for _, secret := range []string{tn.PublishSecret, tn.Key} {
					if len(secret) >= 8 {
						assert.NotContainsf(t, err.Error(), secret, "отказ цитирует секрет арендатора %q: %v", tn.ID, err)
					}
				}
			}
		})
	}
}

// Обычный режим (ADR-0075): publish_auth — network или basic. Один арендатор
// без поля получает network, при двух и более способ объявлен у каждого,
// отключённые считаются тоже (FR-62). Секрет есть только у basic и там
// обязателен: из [A-Za-z0-9._~-], не короче minPublishSecretBytes, не равен
// ни одному ключу подписи, test_key и чужому секрету. id basic-арендатора —
// логин, латиницей. client_id — свободной формы.
func TestCheckPublishAuthNormalMode(t *testing.T) {
	undeclared := func(id string) Tenant { return with(network(id), func(t *Tenant) { t.PublishAuth = "" }) }
	checkPublishCases(t, false, []publishCase{
		{name: "один арендатор без поля — network", tenants: []Tenant{undeclared("default")}},
		{name: "два арендатора, оба объявлены", tenants: []Tenant{network("a"), basic("b", secretB)}},
		{
			name:    "второй без объявления",
			tenants: []Tenant{network("a"), undeclared("b")},
			want:    `арендатор "b": publish_auth не объявлен — при двух и более арендаторах`,
		},
		{
			name:    "отключённый без объявления тоже считается",
			tenants: []Tenant{network("a"), with(undeclared("b"), func(t *Tenant) { t.Enabled = false })},
			want:    `арендатор "b": publish_auth не объявлен`,
		},
		{
			name:    "оба без объявления называются оба",
			tenants: []Tenant{undeclared("a"), undeclared("b")},
			want:    `арендатор "a": publish_auth не объявлен`,
		},
		{
			name:    "значение не из перечня",
			tenants: []Tenant{with(network("a"), func(t *Tenant) { t.PublishAuth = "Basic" })},
			want:    `арендатор "a": publish_auth = "Basic" — допустимы network, basic`,
		},
		{
			name:    "секрет при network",
			tenants: []Tenant{with(network("a"), func(t *Tenant) { t.PublishSecret = secretA })},
			want:    `арендатор "a": publish_secret задан без publish_auth = "basic"`,
		},
		{
			name:    "файл секрета при network",
			tenants: []Tenant{with(network("a"), func(t *Tenant) { t.PublishSecretFile = "/run/secrets/a" })},
			want:    `арендатор "a": publish_secret_file задан без publish_auth = "basic"`,
		},
		{
			name:    "секрет у единственного без поля",
			tenants: []Tenant{with(undeclared("a"), func(t *Tenant) { t.PublishSecret = secretA })},
			want:    `арендатор "a": publish_secret задан без publish_auth = "basic"`,
		},
		{
			name:    "basic без секрета",
			tenants: []Tenant{basic("a", "")},
			want:    `арендатор "a": publish_auth = "basic" без секрета публикации — задайте publish_secret или publish_secret_file`,
		},
		{
			name:    "basic с файлом секрета, который не прочитан, — второго отказа нет",
			tenants: []Tenant{with(basic("a", ""), func(t *Tenant) { t.PublishSecretFile = "/run/secrets/a" })},
		},
		{name: "секрет ровно 32 байта", tenants: []Tenant{basic("a", strings.Repeat("s", 32))}},
		{
			name:    "секрет 31 байт",
			tenants: []Tenant{basic("a", strings.Repeat("s", 31))},
			want:    `арендатор "a": publish_secret: секрет публикации короче 32 байт`,
		},
		{
			name:    "пробел в секрете",
			tenants: []Tenant{basic("a", secretA[:20]+" "+secretA[20:])},
			want:    `арендатор "a": publish_secret: в секрете публикации допустимы латинские буквы, цифры`,
		},
		{
			name:    "кириллица в секрете",
			tenants: []Tenant{basic("a", secretA+"секрет")},
			want:    `арендатор "a": publish_secret: в секрете публикации допустимы латинские буквы, цифры`,
		},
		{
			name:    "знак, который rawurlencode кодирует",
			tenants: []Tenant{basic("a", secretA+"+")},
			want:    `арендатор "a": publish_secret: в секрете публикации допустимы`,
		},
		{
			name:    "секрет равен своему ключу подписи",
			tenants: []Tenant{with(basic("a", secretA), func(t *Tenant) { t.Key = secretA })},
			want:    `арендатор "a": секрет публикации совпадает с ключом подписи, которым владеет арендатор "a"`,
		},
		{
			name:    "секрет равен ключу подписи соседа",
			tenants: []Tenant{basic("a", secretA), with(network("b"), func(t *Tenant) { t.Key = secretA })},
			want:    `арендатор "a": секрет публикации совпадает с ключом подписи, которым владеет арендатор "b"`,
		},
		{
			name:    "секрет равен ключу отключённого соседа",
			tenants: []Tenant{basic("a", secretA), with(network("b"), func(t *Tenant) { t.Key = secretA; t.Enabled = false })},
			want:    `арендатор "a": секрет публикации совпадает с ключом подписи, которым владеет арендатор "b"`,
		},
		{
			name:    "секрет равен test_key",
			testKey: secretA,
			tenants: []Tenant{basic("a", secretA)},
			want:    `арендатор "a": секрет публикации совпадает с security.test_key`,
		},
		{
			name:    "секреты двух арендаторов совпадают",
			tenants: []Tenant{basic("a", secretA), basic("b", secretA)},
			want:    `арендатор "a" и арендатор "b": секреты публикации совпадают`,
		},
		{
			name:    "id basic-арендатора не латиницей",
			tenants: []Tenant{basic("портал", secretA)},
			want:    `арендатор "портал": при publish_auth = "basic" id — логин Basic`,
		},
		{name: "id network-арендатора не латиницей допустим", tenants: []Tenant{network("портал"), network("b")}},
		{name: "пустой id оставлен правилу id", tenants: []Tenant{basic("", secretA)}},
		{
			name:    "client_id свободной формы",
			tenants: []Tenant{with(network("a"), func(t *Tenant) { t.ClientID = "portal-a" }), network("b")},
		},
	})
}

// Облачные clientId случаев — хеши лицензий: 32 знака нижнего hex.
const (
	cloudClientA = "6f1ed002ab5595859014ebf0951522d9"
	cloudClientB = "0b4e7a0e5fe84ad35fb5f95b9ceeac79"
)

// cloud — облачный арендатор: clientId — хеш лицензии, ключ полной длины.
func cloud(id, clientID string) Tenant {
	return Tenant{ID: id, Key: key32 + "-" + id, ClientID: clientID, Enabled: true}
}

// Облачный режим (ADR-0076): публикацию каждого арендатора проверяет подпись,
// поэтому publish_auth и секрет запрещены. client_id обязателен: хеш
// лицензии, нижний hex из 32 знаков, не хеш ключа DEMO. Ключ подписи не
// короче MinKeyBytes и не совпадает с ключом соседа, отключённого тоже. id
// пишется латиницей: он префикс пути shared_server_address (ADR-0078).
func TestCheckPublishAuthCloudMode(t *testing.T) {
	checkPublishCases(t, true, []publishCase{
		{
			name:    "два облачных арендатора без publish_auth",
			tenants: []Tenant{cloud("a", cloudClientA), cloud("b", cloudClientB)},
		},
		{
			name:    "publish_auth = network",
			tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.PublishAuth = PublishAuthNetwork })},
			want:    `арендатор "a": publish_auth в облачном режиме не задаётся`,
		},
		{
			name:    "publish_auth = basic",
			tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.PublishAuth = PublishAuthBasic })},
			want:    `арендатор "a": publish_auth в облачном режиме не задаётся`,
		},
		{
			name:    "секрет публикации",
			tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.PublishSecret = secretA })},
			want:    `арендатор "a": publish_secret в облачном режиме не задаётся`,
		},
		{
			name:    "файл секрета публикации",
			tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.PublishSecretFile = "/run/secrets/a" })},
			want:    `арендатор "a": publish_secret_file в облачном режиме не задаётся`,
		},
		{
			name:    "без client_id",
			tenants: []Tenant{cloud("a", "")},
			want:    `арендатор "a": client_id не задан — в облачном режиме он обязателен`,
		},
		{
			name:    "client_id верхним регистром",
			tenants: []Tenant{cloud("a", strings.ToUpper(cloudClientA))},
			want:    `арендатор "a": client_id = "` + strings.ToUpper(cloudClientA) + `" — в облачном режиме это хеш лицензии`,
		},
		{
			name:    "client_id в 31 знак",
			tenants: []Tenant{cloud("a", cloudClientA[:31])},
			want:    `арендатор "a": client_id = "` + cloudClientA[:31] + `" — в облачном режиме это хеш лицензии`,
		},
		{
			name:    "client_id свободной формы",
			tenants: []Tenant{cloud("a", "portal-a")},
			want:    `арендатор "a": client_id = "portal-a" — в облачном режиме это хеш лицензии`,
		},
		{
			name:    "client_id ключа DEMO",
			tenants: []Tenant{cloud("a", "9300e3d70f5eb313b91e90b11fe0bdea")},
			want:    `арендатор "a": client_id — хеш ключа лицензии DEMO`,
		},
		{name: "ключ ровно 32 байта", tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.Key = key32 })}},
		{
			name:    "ключ 31 байт",
			tenants: []Tenant{with(cloud("a", cloudClientA), func(t *Tenant) { t.Key = key32[:31] })},
			want:    `арендатор "a": ключ подписи короче 32 байт — в облачном режиме`,
		},
		{
			name: "ключи двух арендаторов совпадают",
			tenants: []Tenant{
				with(cloud("a", cloudClientA), func(t *Tenant) { t.Key = key32 }),
				with(cloud("b", cloudClientB), func(t *Tenant) { t.Key = key32 }),
			},
			want: `арендатор "a" и арендатор "b": одинаковый ключ подписи`,
		},
		{
			name: "ключ отключённого соседа тоже считается",
			tenants: []Tenant{
				with(cloud("a", cloudClientA), func(t *Tenant) { t.Key = key32 }),
				with(cloud("b", cloudClientB), func(t *Tenant) { t.Key = key32; t.Enabled = false }),
			},
			want: `арендатор "a" и арендатор "b": одинаковый ключ подписи`,
		},
		{
			name:    "id не латиницей",
			tenants: []Tenant{cloud("портал", cloudClientA)},
			want:    `арендатор "портал": в облачном режиме id — префикс пути shared_server_address`,
		},
		{name: "id из латиницы, цифр, «.», «_» и «-»", tenants: []Tenant{cloud("Portal_1.a-b", cloudClientA)}},
		{name: "негодный id оставлен правилу id", tenants: []Tenant{cloud("-a", cloudClientA)}},
	})
}

// Отказ называет все нарушения набора, а не первое: эксплуатант, правящий
// конфигурацию, видит их за один запуск config.
func TestCheckPublishAuthNamesEveryProblem(t *testing.T) {
	err := CheckPublishAuth(false, "", []Tenant{
		with(network("a"), func(t *Tenant) { t.PublishAuth = "" }),
		basic("b", ""),
	})

	require.Errorf(t, err, "набор с двумя нарушениями обязан отвергаться")
	for _, want := range []string{`арендатор "a": publish_auth не объявлен`, `арендатор "b": publish_auth = "basic" без секрета`} {
		assert.Containsf(t, err.Error(), want, "отказ называет каждое нарушение: %v", err)
	}
}
