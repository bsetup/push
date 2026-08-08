package push

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Ядро отказывает прикладными кодами протокола, и каждый его отказ обязан
// доезжать до транспорта через ту же единственную точку отображения, что и
// ошибки channel и tenant (NFR-12, development.md §4).
func TestErrorsCarryProtocolCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want protocol.Code
	}{
		{name: "история не читается", err: ErrLastMessages, want: protocol.CodeCouldNotGetLastMessages},
		{name: "нет публичного канала соединения", err: ErrPublicChannelRequired, want: protocol.CodePublicChannelIDRequired},
		{name: "запрос не разобран", err: ErrWrongRequestData, want: protocol.CodeWrongRequestData},
		{name: "команда недоступна", err: ErrCommandNotAllowed, want: protocol.CodeCommandNotAllowed},
		{name: "команда не опознана", err: ErrWrongRequestCommand, want: protocol.CodeWrongRequestCommand},
		{name: "слишком много сообщений", err: ErrTooManyMessages, want: protocol.CodeTooManyMessages},
		{name: "получателей нет", err: ErrNoChannels, want: protocol.CodeNoChannelsFound},
		{name: "слишком много каналов", err: ErrTooManyChannels, want: protocol.CodeTooManyChannels},
		{name: "негодный идентификатор канала", err: ErrInvalidChannelID, want: protocol.CodeInvalidChannelID},
		{name: "приватный канал недоступен", err: ErrPrivateChannelNotAllowed, want: protocol.CodePrivateChannelNotAllowed},
		{name: "подпись канала не сошлась", err: ErrInvalidChannelSignature, want: protocol.CodeInvalidChannelSignature},
		{name: "превышена частота запросов", err: ErrTooManyRequests, want: protocol.CodeTooManyConnections},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wrapped := fmt.Errorf("публикация арендатора %q: %w", "portal-a", tt.err)

			got, ok := protocol.CodeOf(wrapped)
			require.Truef(t, ok, "ошибка ядра %v обязана нести протокольный код", tt.err)
			assert.Equalf(t, tt.want, got, "ошибка ядра %v обязана отображаться в код %d", tt.err, int(tt.want))
			assert.NotEmptyf(t, got.Text(), "код %d обязан иметь текст для клиента", int(tt.want))
			assert.Truef(t, errors.Is(wrapped, tt.err), "обёртывание не должно ломать errors.Is по sentinel-значению")
		})
	}
}

// Разные отказы — разные коды: одинаковый код у двух ошибок означал бы, что
// клиент не различает причины, а тест на модель доверия проходит вхолостую.
//
// Речь именно об ошибках ядра. Код 4029 у ErrTooManyRequests делит с
// вытеснением по max_conn_per_channel (hub.ReasonEvicted), но то не ошибка
// запроса, а причина закрытия соединения, и приходит она клиенту другим путём.
func TestErrorCodesAreDistinct(t *testing.T) {
	errs := []error{
		ErrLastMessages, ErrPublicChannelRequired, ErrWrongRequestData, ErrCommandNotAllowed,
		ErrWrongRequestCommand, ErrTooManyMessages, ErrNoChannels, ErrTooManyChannels,
		ErrInvalidChannelID, ErrPrivateChannelNotAllowed, ErrInvalidChannelSignature,
		ErrTooManyRequests,
	}

	seen := map[protocol.Code]error{}
	for _, err := range errs {
		code, ok := protocol.CodeOf(err)
		require.Truef(t, ok, "ошибка ядра %v обязана нести протокольный код", err)
		require.Nilf(t, seen[code], "код %d занят и ошибкой %v, и ошибкой %v", int(code), seen[code], err)
		seen[code] = err
	}
}
