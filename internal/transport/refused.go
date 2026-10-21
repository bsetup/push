package transport

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// publicationRefused пишет и считает публикацию доверенного маршрута pub,
// отвергнутую прикладным кодом: неразобранный CHANNEL_ID, тело не по схеме,
// лимиты сообщений и каналов, модель доверия (4010, 4013–4021). У портала это
// потерянное сообщение, а PHP код ответа не читает вовсе — текстовому хиту 200
// ушёл раньше отказа, а 400 protobuf никто не разбирает (ADR-0004). Поэтому
// запись — warn, видимая на уровне журнала по умолчанию, с кодом, арендатором
// и источником, и счётчик на каждый отказ (NFR-13). Портал, шлющий отвергаемое
// потоком, залил бы журнал строкой на запрос: записи прореживаются по
// арендатору и коду (internal/logrepeat), метрика не прореживается.
//
// Отказ исполнения (ErrNotExecuted) сюда не относится — его пишет ядро; отказ
// без кода (413, 408, 500) — общая точка отображения. Недоверенные маршруты
// остаются на debug: их отказы — ошибки клиентов браузера, а не потери портала.
// Возвращает, записан ли отказ.
func (s *Server) publicationRefused(r *http.Request, log *slog.Logger, tn *tenant.Tenant, client netip.Addr, err error) bool {
	if errors.Is(err, push.ErrNotExecuted) {
		return false
	}
	code, ok := protocol.CodeOf(err)
	if !ok {
		return false
	}
	id := ""
	if tn != nil {
		id = tn.ID
	}
	mode := "text"
	if binaryMode(r) {
		mode = "protobuf"
	}
	s.metrics.PublicationRefused(id, int(code))
	s.repeats.Log(r.Context(), log, slog.LevelWarn, fmt.Sprintf("pub-refused/%s/%d", id, code),
		"публикация доверенного маршрута отвергнута",
		slog.Int("code", int(code)), slog.String("tenant", id), slog.String("mode", mode),
		slog.String("client", clientKey(client)), slog.Any("error", err))
	return true
}
