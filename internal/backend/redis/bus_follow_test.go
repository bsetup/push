package redis

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Правила чтения шины без сервера (ADR-0080, п. 8): позиция идёт только
// чтением, подписка без позиции кончается Resync, «сервер не ответил» — только
// по истечении срока, отпечаток и якоря различимы.

// Позиция идёт за прочитанным, а не за якорем тишины: чужая запись e, вставшая
// в поток между сроком ожидания и якорем, читается следующей страницей, а не
// остаётся позади. За ней — f, пришедшая после якоря, ровно один раз.
func TestStreamSilenceAnchorIsReadNotAssigned(t *testing.T) {
	b := newOfflineBus(t, BusOptions{})
	a0, a3 := anchorAt("1-0"), anchorAt("3-0")
	e := envelopeAt(t, "2-0", "host-a-1-a", "e")
	f := envelopeAt(t, "4-0", "host-a-1-a", "f")
	src := &scripted{
		anchors: []position{positionOf(a3)},
		waits:   []error{goredis.Nil, nil},
		pages: func(from string, call int) []goredis.XMessage {
			switch {
			case from == a0.ID && call == 0:
				return []goredis.XMessage{a0}
			case from == a0.ID && call == 1:
				return []goredis.XMessage{a0, e, a3}
			case from == a0.ID:
				return []goredis.XMessage{a0, e, a3, f}
			case from == a3.ID:
				return []goredis.XMessage{a3, f}
			case from == f.ID:
				return []goredis.XMessage{f}
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := make(chan push.Envelope, streamBuffer)
	go b.run(ctx, src, positionOf(a0), nil, stream)

	assert.Equalf(t, "e", nextOf(t, stream).Message.GetBody(),
		"запись между сроком тишины и якорем обязана прийти: позиция не перескакивает на якорь")
	assert.Equalf(t, "f", nextOf(t, stream).Message.GetBody(),
		"следующая запись приходит один раз: позиция идёт за прочитанным")
}

// Подписка, не установленная с первой попытки, позиции не имеет: после
// разрыва — Broken, затем Resync от первого якоря и живые конверты. Читать
// поток от пустой позиции нельзя — Redis такое начало отвергает.
func TestStreamWithoutPositionResyncs(t *testing.T) {
	b := newOfflineBus(t, BusOptions{})
	fresh := anchorAt("3-0")
	live := envelopeAt(t, "4-0", "host-a-1-a", "живой")
	src := &scripted{
		anchors: []position{positionOf(fresh)},
		pages: func(from string, _ int) []goredis.XMessage {
			if from == fresh.ID {
				return []goredis.XMessage{fresh, live}
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := make(chan push.Envelope, streamBuffer)
	go b.run(ctx, src, position{}, errors.New("якорь в потоке шины: связи нет"), stream)

	assert.Truef(t, nextOf(t, stream).Broken, "неустановленная подписка — разрыв: первой идёт Broken")
	env := nextOf(t, stream)
	assert.Truef(t, env.Resync, "позиции не было — непрерывность не доказать: ждали Resync, пришло %+v", env)
	assert.Equalf(t, "живой", nextOf(t, stream).Message.GetBody(), "после Resync — записи за первым якорем")
}

// «Сервер не ответил дольше срока» — только когда срок ожидания вышел:
// истёк срок контекста или сокета, ожидание длилось не меньше ReadIdle, и это
// не подключение. Обрыв связи, отмена при остановке и таймаут подключения
// названы своими причинами (site/content/docs/deployment/monitoring.md).
func TestStreamWaitFailureNamesSilenceOnlyAfterDeadline(t *testing.T) {
	const idle = 30 * time.Second
	readTimeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	dialTimeout := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	cases := map[string]struct {
		err     error
		waited  time.Duration
		silence bool
	}{
		"срок контекста вышел":              {err: context.DeadlineExceeded, waited: idle + time.Second, silence: true},
		"срок сокета вышел":                 {err: readTimeout, waited: idle + time.Second, silence: true},
		"обрыв связи: Redis перезапущен":    {err: io.EOF, waited: idle + time.Second},
		"отмена при остановке":              {err: context.Canceled, waited: idle + time.Second},
		"таймаут подключения":               {err: dialTimeout, waited: idle + time.Second},
		"таймаут раньше срока ожидания":     {err: readTimeout, waited: idle - time.Second},
		"ровно срок ожидания и срок вышел":  {err: context.DeadlineExceeded, waited: idle, silence: true},
		"обрыв связи сразу после ожидания":  {err: io.EOF, waited: 0},
		"отказ сервера на команду ожидания": {err: errors.New("ERR syntax error"), waited: 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := waitFailure(c.err, c.waited, idle)

			require.ErrorIsf(t, err, c.err, "причина обязана остаться в цепочке отказа")
			if c.silence {
				assert.Containsf(t, err.Error(), "сервер не ответил дольше 30s", "срок вышел — молчание связи: %v", err)
			} else {
				assert.NotContainsf(t, err.Error(), "не ответил", "не молчание — своя причина: %v", err)
			}
		})
	}
}

// Отпечаток записи не зависит от порядка обхода map: поля идут по именам, и
// у записи с двумя полями он один и тот же на каждом вызове. Значения,
// переставленные между полями, — другая запись.
func TestStreamDigestFollowsFieldNames(t *testing.T) {
	values := map[string]any{fieldEnvelope: "конверт", fieldAnchor: "host-a-1-a 1", "zz": "третье"}
	want := digest(values)
	for range 64 {
		require.Equalf(t, want, digest(values), "отпечаток одной записи обязан быть одним на каждом вызове")
	}
	swapped := map[string]any{fieldEnvelope: "host-a-1-a 1", fieldAnchor: "конверт", "zz": "третье"}
	assert.NotEqualf(t, want, digest(swapped), "значения, переставленные между полями, — другая запись")

	two := goredis.XMessage{ID: "1-1", Values: map[string]any{"a": "1", "b": "2"}}
	_, ok := continues(positionOf(two), []goredis.XMessage{two})
	assert.Truef(t, ok, "запись с двумя полями доказывает непрерывность от себя самой")
}

// Якоря одного процесса различимы: значение — uid и номер якоря. Якорь,
// заведённый заново в потоке после потери данных, не совпадёт с прежним по
// отпечатку, даже попав в тот же ID.
func TestStreamAnchorsOfOneProcessDiffer(t *testing.T) {
	b := newOfflineBus(t, BusOptions{})

	first, second := b.anchorValue(), b.anchorValue()

	assert.NotEqualf(t, first, second, "два якоря одного процесса обязаны различаться")
	assert.Truef(t, anchorOf(first, streamOwn) && anchorOf(second, streamOwn),
		"значение якоря начинается с uid процесса: %q, %q", first, second)
}

// anchorOf — значение якоря принадлежит процессу origin: «<uid> <номер>».
func anchorOf(value any, origin string) bool {
	s, ok := value.(string)
	return ok && strings.HasPrefix(s, origin+" ")
}
