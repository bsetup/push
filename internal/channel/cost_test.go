package channel

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const defaultHeaderBytes = 64 << 10

const maxHeaderBytes = 1 << 20

func fillTo(elem string, limit int) string {
	n := (limit + 1) / (len(elem) + 1)
	return strings.TrimSuffix(strings.Repeat(elem+"/", n), "/")
}

func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestSeparatorFloodCostsNoMoreMemoryThanItself(t *testing.T) {
	raw := strings.Repeat("/", maxHeaderBytes)
	v := labVerifier(t).WithTestKey([]byte("диагностический ключ стенда"))

	parsed := allocated(func() {
		_, err := v.ParseChannelID(raw, true)
		assert.ErrorIsf(t, err, ErrWrongChannelID, "список из пустых элементов обязан отвергаться")
	})
	assert.LessOrEqualf(t, parsed, uint64(len(raw)),
		"разбор %d разделителей выделил %d байт: больше самого входа", len(raw), parsed)

	marked := allocated(func() {
		assert.Falsef(t, v.Diagnostic(raw), "пустые элементы диагностическим запрос не делают")
	})
	assert.LessOrEqualf(t, marked, uint64(len(raw)),
		"пометка %d разделителей выделила %d байт: больше самого входа", len(raw), marked)
}

func BenchmarkParseChannelID(b *testing.B) {
	v, err := NewVerifier("sha1", []byte(labKey))
	if err != nil {
		b.Fatalf("sha1 — алгоритм по умолчанию: %v", err)
	}
	pair := labPriv + ":" + labPub + "." + labSigPair
	cases := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"клиент/2 элемента", labPriv + "." + labSigPriv + "/" + pair, true},
		{"умолчание/подписанные приватные", fillTo(labPriv+"."+labSigPriv, defaultHeaderBytes), true},
		{"умолчание/подписанные пары", fillTo(pair, defaultHeaderBytes), true},
		{"потолок/подписанные приватные", fillTo(labPriv+"."+labSigPriv, maxHeaderBytes), true},
		{"потолок/подписанные пары", fillTo(pair, maxHeaderBytes), true},
		{"потолок/разделители", strings.Repeat("/", maxHeaderBytes), false},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.raw)))
			b.ReportAllocs()
			var refs []Ref
			for b.Loop() {
				refs, err = v.ParseChannelID(tc.raw, true)
				if (err == nil) != tc.ok {
					b.Fatalf("разбор %d байт: ожидался успех %t, ошибка %v", len(tc.raw), tc.ok, err)
				}
			}
			b.ReportMetric(float64(len(refs)), "refs/op")
		})
	}
}
