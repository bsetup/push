package storetest

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Партия Commit (ADR-0040): n последовательных mid и запись всех сообщений со
// сроком одной операцией. Сообщения без срока (FR-28) и без получателей mid
// получают, а в историю не попадают.
func testCommitIssuesConsecutiveIDs(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	first := commit(t, st, tenantA,
		draft("m1", dayExpiry, ref),
		draft("эфемерное", 0, ref),
		draft("в никуда", dayExpiry),
		draft("m2", dayExpiry, ref),
	)
	second := commit(t, st, tenantA, draft("m3", dayExpiry, ref))

	all := append(append([]protocol.MessageID(nil), first...), second...)
	var want uint64
	for _, id := range all {
		want++
		assert.Equalf(t, want, id.Counter(),
			"mid партий идут подряд, в порядке черновиков и без дыр: выдано %s", digits(all))
		assert.Equalf(t, base.Unix()+1, id.Created().Unix(),
			"свежий счётчик заводится на секунду вперёд (П5-06), и вся партия — в одной секунде: выдано %s", id)
	}

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "выборка истории обязана проходить")
	assert.Equalf(t, []string{"m1", "m2", "m3"}, bodies(got),
		"в истории — только сообщения со сроком и получателями (FR-28)")
	require.Lenf(t, got, 3, "в истории три сообщения")
	for i, want := range []protocol.MessageID{first[0], first[3], second[0]} {
		assert.Equalf(t, want.Bytes(), got[i].GetId(), "сообщение %q обязано хранить выданный ему mid", got[i].GetBody())
		assert.Equalf(t, uint32(want.Created().Unix()), got[i].GetCreated(), //nolint:gosec // секунды mid помещаются в uint32 до 2106 года
			"created сообщения %q — секунды его mid, других часов у сообщения нет (ADR-0002)", got[i].GetBody())
	}
}

// Читатель видит партию целиком или не видит вовсе, и партия соседнего
// пишущего получает mid только после того, как эта стала видна: mid k в
// истории означает, что все меньшие mid того же канала уже там. Клиент
// long-polling берёт курсором последний mid ответа, и меньший, ставший видимым
// позже, он не докачает никогда (ADR-0039, I1, ADR-0040). Пишущих несколько:
// выдача mid и запись двумя отдельными шагами при одном пишущем видимости не
// ломают, а при нескольких — ломают.
func testCommitIsVisibleAsWhole(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	VisibleAsWhole(t, []Store{st, st, st}, st, tenantA, privateRef(t, chanA))
}

// VisibleAsWhole проверяет видимость партий под конкурентным чтением:
// writers — по пишущей горутине на элемент (один экземпляр драйвера или
// разные пулы на одной базе), reader читает историю канала ref, пока пишущие
// работают. Каждое чтение обязано видеть непрерывный префикс счётчиков; хотя
// бы одно чтение обязано застать запись незаконченной — иначе проверка ничего
// не проверила.
func VisibleAsWhole(t *testing.T, writers []Store, reader Store, tenant string, ref channel.Ref) {
	t.Helper()
	const partitions = 20
	var finished atomic.Int32
	failed := make(chan error, len(writers))
	for w, st := range writers {
		go func() {
			defer finished.Add(1)
			for p := 1; p <= partitions; p++ {
				drafts := make([]push.Draft, p)
				for i := range drafts {
					drafts[i] = draft(fmt.Sprintf("w%d-p%02d-%02d", w, p, i), dayExpiry, ref)
				}
				if _, err := st.Commit(context.Background(), tenant, drafts); err != nil {
					failed <- err
					return
				}
				// Уступить читателю: драйвер в памяти без единой точки
				// ожидания иначе дописывает всё раньше первого чтения, если
				// процессор у теста один.
				runtime.Gosched()
			}
		}()
	}

	total := uint64(partitions*(partitions+1)/2) * uint64(len(writers)) //nolint:gosec // длина среза неотрицательна
	var (
		cursor protocol.MessageID
		seen   uint64
		early  int
	)
	for seen < total {
		writing := int(finished.Load()) < len(writers)
		got, err := reader.Since(t.Context(), tenant, []channel.Ref{ref}, cursor)
		require.NoErrorf(t, err, "выборка истории обязана проходить во время записи")
		select {
		case err := <-failed:
			require.NoErrorf(t, err, "Commit партии обязан проходить")
		default:
		}
		if writing && len(got) > 0 {
			early++
		}
		for i, m := range got {
			id, err := protocol.MessageIDFromBytes(m.GetId())
			require.NoErrorf(t, err, "mid из истории обязан разбираться")
			// Ровно сто — предел ключа (FR-30): тогда отдан свежий хвост, и
			// начало выборки законно дальше курсора.
			if i > 0 || len(got) < 100 {
				require.Equalf(t, seen+1, id.Counter(),
					"виден mid %s, а mid со счётчиком %d — ещё нет: партия видна не целиком", id, seen+1)
			}
			seen = id.Counter()
			cursor = id
		}
		if !writing {
			require.NotEmptyf(t, got, "запись закончена, а в истории %d из %d сообщений", seen, total)
		}
	}
	require.Positivef(t, early,
		"ни одно чтение не застало запись незаконченной: проверка видимости при конкурентной записи ничего не проверила")
}

// Отказ посреди партии не оставляет ни mid, ни строки: тело, которое нельзя
// закодировать, — ядовитое сообщение, и вместе с ним не записываются его
// соседи по партии, а счётчик не сдвигается. Повторить их по одному — дело
// ядра (ADR-0040).
func testCommitFailureLeavesNothing(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	ids, err := st.Commit(t.Context(), tenantA, []push.Draft{
		draft("до", dayExpiry, ref),
		// Строка protobuf обязана быть UTF-8: такое тело не кодируется.
		draft("\xff яд", dayExpiry, ref),
		draft("после", dayExpiry, ref),
	})
	require.Errorf(t, err, "партия с телом, которое нельзя закодировать, обязана отказать")
	assert.Emptyf(t, ids, "отказавшая партия не выдаёт mid")
	assert.Falsef(t, errors.Is(err, push.ErrUncertain),
		"отказ по данным — определённый, ядро обязано повторить партию по одному: %v", err)

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "выборка истории обязана проходить")
	assert.Emptyf(t, bodies(got), "отказавшая партия не оставляет в истории ни строки")
	last, err := st.LastID(t.Context(), tenantA, []channel.Ref{ref})
	require.NoErrorf(t, err, "последний mid обязан читаться")
	assert.Truef(t, last.IsZero(), "у канала после отказавшей партии нет последнего mid: получено %s", last)

	next := commit(t, st, tenantA, draft("следом", dayExpiry, ref))
	assert.Equalf(t, uint64(1), next[0].Counter(),
		"отказавшая партия не расходует mid: следующая выдача — %s", next[0])
}

// Партия из ста сообщений по ста получателям — предел батча PHP и предел
// каналов на сообщение (ADR-0032) — проходит одной операцией.
func testCommitLargePartition(t *testing.T, newStore Factory) {
	const size = 100
	clk := newClock()
	st := newStore(t, clk.options())

	refs := make([]channel.Ref, size)
	for i := range refs {
		refs[i] = privateRef(t, fmt.Sprintf("%032x", i+1))
	}
	drafts := make([]push.Draft, size)
	for i := range drafts {
		drafts[i] = draft(fmt.Sprintf("m%03d", i), dayExpiry, refs...)
	}
	ids := commit(t, st, tenantA, drafts...)

	for _, r := range []channel.Ref{refs[0], refs[size-1]} {
		got, err := st.Since(t.Context(), tenantA, []channel.Ref{r}, protocol.MessageID{})
		require.NoErrorf(t, err, "выборка истории канала %s обязана проходить", r.Private)
		require.Lenf(t, got, size, "канал %s обязан получить все сообщения партии", r.Private)
		assert.Equalf(t, ids[0].Bytes(), got[0].GetId(), "первое сообщение канала — первое в партии")
		assert.Equalf(t, ids[size-1].Bytes(), got[size-1].GetId(), "последнее сообщение канала — последнее в партии")
	}
	last, err := st.LastID(t.Context(), tenantA, refs)
	require.NoErrorf(t, err, "последний mid по всем каналам обязан читаться")
	assert.Equalf(t, ids[size-1].String(), last.String(), "последний mid каналов партии — последний mid партии")
}

// draft — черновик партии.
func draft(body string, expiry uint32, rcpt ...channel.Ref) push.Draft {
	return push.Draft{Message: &pb.OutgoingMessage{Body: body, Expiry: expiry}, Rcpt: rcpt}
}

// commit фиксирует партию и требует успеха.
func commit(t *testing.T, st Store, tenant string, drafts ...push.Draft) []protocol.MessageID {
	t.Helper()
	ids, err := st.Commit(t.Context(), tenant, drafts)
	require.NoErrorf(t, err, "Commit(%q) партии из %d обязан пройти", tenant, len(drafts))
	require.Lenf(t, ids, len(drafts), "Commit обязан выдать mid каждому черновику партии")
	return ids
}
