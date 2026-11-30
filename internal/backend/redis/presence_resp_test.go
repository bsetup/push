package redis

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Уборка мёртвой записи процесса — один условный скрипт (FR-40), как партия и
// сборщик мусора (ADR-0082): между выборкой (SMEMBERS+MGET) и удалением
// запись успевает перепубликоваться (PublishStats), и безусловные SREM+DEL
// уносили бы свежую запись живого процесса. Поддельный сервер отдаёт одну
// протухшую запись; журнал команд обязан показать EVAL со значением,
// которое видела выборка, и не показать безусловных DEL/SREM.
func TestProcessCleanupIsOneConditionalScript(t *testing.T) {
	uid := "host-1-84213-9f2c7a1b"
	stale, err := json.Marshal(push.ProcessStats{UID: uid, PID: 84213, At: time.Unix(0, 0)})
	require.NoErrorf(t, err, "протухшая запись процесса обязана собираться")
	raw := string(stale)
	clock := &fixedClock{at: time.Unix(0, 0).Add(131 * time.Second)}
	var log commandLog
	addr := startRESPServer(t, &respServer{own: func(args []string) (string, bool) {
		log.add(args)
		switch strings.ToLower(args[0]) {
		case "evalsha":
			return "-NOSCRIPT No matching script. Please use EVAL.\r\n", true
		case "eval":
			return ":1\r\n", true
		case "smembers":
			return "*1\r\n$" + strconv.Itoa(len(uid)) + "\r\n" + uid + "\r\n", true
		case "mget":
			return "*1\r\n$" + strconv.Itoa(len(raw)) + "\r\n" + raw + "\r\n", true
		}
		return "", false
	}})
	p, err := NewPresence(PresenceOptions{
		DSN: "redis://" + addr + "/0", OnlineTTL: 120 * time.Second, OnlineDelta: 10 * time.Second,
		Now: clock.Now, Logger: newLogBuffer().logger(),
	})
	require.NoErrorf(t, err, "реестр присутствия собирается")
	t.Cleanup(func() { _ = p.Close() })

	got, err := p.Processes(t.Context())

	require.NoErrorf(t, err, "чтение списка процессов обязано пройти")
	assert.Emptyf(t, got, "протухшая запись в выдачу не попадает (FR-40)")
	evals := log.named("eval")
	require.Lenf(t, evals, 1, "уборка мёртвой записи — один скрипт, а не безусловный конвейер")
	args := evals[0]
	require.Lenf(t, args, 7, "скрипт несёт источник, число ключей, индекс, запись, uid и наблюдённое значение")
	assert.Containsf(t, args[1], "GET", "скрипт перечитывает запись: безусловного удаления больше нет")
	assert.Equalf(t, "2", args[2], "у скрипта два ключа: индекс и запись")
	assert.Equalf(t, processIndexKey(p.prefix), args[3], "первый ключ — индекс процессов")
	assert.Equalf(t, p.processKey(uid), args[4], "второй ключ — запись процесса")
	assert.Equalf(t, uid, args[5], "uid — член, снимаемый из индекса")
	assert.Equalf(t, raw, args[6],
		"последний аргумент — наблюдённое значение записи: по нему скрипт отличит её от перепубликованной")
	for _, name := range []string{"del", "srem"} {
		assert.Emptyf(t, log.named(name),
			"безусловная команда %s уносила бы свежую запись, перепубликованную между выборкой и уборкой",
			strings.ToUpper(name))
	}
}
