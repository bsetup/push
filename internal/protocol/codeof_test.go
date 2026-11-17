package protocol

import (
	"errors"
	"fmt"
	"testing"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Sentinel-ошибки, объявленные в channel и tenant, обязаны замкнуться здесь на
// численные коды. Ошибки о кодах не знают — отображение собрано одной таблицей в этом пакете (development.md §4).
func TestCodeOfClosesSentinelErrorsOnNumericCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want Code
	}{
		{name: "неверный CHANNEL_ID — 4010", err: channel.ErrWrongChannelID, want: CodeWrongChannelID},
		{name: "арендатор не определён — 4025", err: tenant.ErrTenantRequired, want: CodeClientIDRequired},
		{name: "арендатор не найден — 4036", err: tenant.ErrUnknownTenant, want: CodeWrongClientID},
		{name: "публикация не доказала права — 4026", err: tenant.ErrPublishUnauthorized, want: CodeWrongRequestSignature},
		{
			name: "отказ защиты публикации с причиной — 4026",
			err:  tenant.PublishRefusal{Reason: tenant.ReasonWrongPassword}, want: CodeWrongRequestSignature,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := CodeOf(tt.err)
			require.Truef(t, ok, "ошибка %v обязана иметь протокольный код", tt.err)
			assert.Equalf(t, tt.want, got, "ошибка %v обязана отображаться в код %d", tt.err, int(tt.want))
			assert.NotEmptyf(t, got.Text(), "код ошибки %v обязан иметь текст для клиента", tt.err)
		})

		t.Run(tt.name+" — обёрнутая", func(t *testing.T) {
			wrapped := fmt.Errorf("разбор запроса: %w", tt.err)
			got, ok := CodeOf(wrapped)
			require.Truef(t, ok, "обёртывание не должно терять протокольный код")
			assert.Equalf(t, tt.want, got, "обёрнутая ошибка отображается в тот же код")
		})
	}
}

// Ошибка без кода не должна молча получать чужой: у отказа, для которого код не
// назначен, нет прикладного представления, и обработчик обязан различить эти
// случаи сам (NFR-13).
func TestCodeOfLeavesForeignErrorsWithoutCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "посторонняя ошибка", err: errors.New("что-то своё")},
		{name: "nil", err: nil},
		{name: "обёртка вокруг посторонней", err: fmt.Errorf("контекст: %w", errors.New("что-то своё"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := CodeOf(tt.err)
			assert.Falsef(t, ok, "ошибке без назначенного кода нельзя приписывать прикладной код")
			assert.Zerof(t, int(got), "при отсутствии кода возвращается нулевое значение, а не догадка")
		})
	}
}

// codedStubError — ошибка пакета, который таблица errorCodes назвать не может.
// Именно так устроен internal/push: он импортирует protocol ради MessageID и
// pb, поэтому обратный импорт был бы циклом.
type codedStubError struct{ code Code }

func (e codedStubError) Error() string {
	return "ошибка пакета, недоступного таблице"
}

func (e codedStubError) Code() Code { return e.code }

// Ошибка, знающая собственный код, отображается через тот же CodeOf: точка
// отображения остаётся единственной (NFR-12), даже когда таблица до ошибки не
// дотягивается.
func TestCodeOfAsksErrorThatKnowsItsOwnCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want Code
	}{
		{name: "ошибка как есть", err: codedStubError{code: CodeTooManyChannels}, want: CodeTooManyChannels},
		{
			name: "обёрнутая",
			err:  fmt.Errorf("публикация: %w", codedStubError{code: CodeTooManyMessages}),
			want: CodeTooManyMessages,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := CodeOf(tt.err)
			require.Truef(t, ok, "ошибка, знающая свой код, обязана его отдавать: %v", tt.err)
			assert.Equalf(t, tt.want, got, "CodeOf обязан вернуть код самой ошибки, а не подобранный по таблице")
		})
	}
}

// Реальные ошибки разбора приходят обёрнутыми в контекст: тест ходит через
// публичный API channel и tenant, а не через голые sentinel-значения, — иначе
// он не заметил бы потерю кода на реальном пути.
func TestCodeOfOnErrorsFromRealCallPaths(t *testing.T) {
	v, err := channel.NewVerifier("sha1", []byte("ключ подписи стенда"))
	require.NoErrorf(t, err, "проверяющий с алгоритмом по умолчанию обязан создаваться")

	_, err = v.ParseChannelID("не-канал", false)
	require.Errorf(t, err, "мусорный CHANNEL_ID обязан отвергаться")
	got, ok := CodeOf(err)
	require.Truef(t, ok, "ошибка разбора CHANNEL_ID обязана нести протокольный код: %v", err)
	assert.Equalf(t, CodeWrongChannelID, got, "разбор CHANNEL_ID отказывает кодом 4010")

	basic := &tenant.Tenant{ID: "portal-a", PublishAuth: config.PublishAuthBasic, PublishSecret: "секрет публикации"}
	err = tenant.AuthorizePublisher(basic, tenant.Credentials{User: "portal-a", Password: "чужой пароль"})
	require.Errorf(t, err, "чужой пароль basic-арендатора обязан отвергаться")
	got, ok = CodeOf(err)
	require.Truef(t, ok, "отказ защиты публикации обязан нести протокольный код: %v", err)
	assert.Equalf(t, CodeWrongRequestSignature, got, "отказ защиты публикации — 4026 (ADR-0075)")
}
