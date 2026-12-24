package app

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uid начинается с hostname и pid: по ним оператор в выводе inspect -processes
// опознаёт хост и процесс без расшифровки случайной строки (ADR-0019).
func TestProcessUIDStartsWithHostnameAndPid(t *testing.T) {
	host, err := os.Hostname()
	require.NoErrorf(t, err, "os.Hostname обязан работать в тестовом окружении")

	uid, err := newProcessUID("")
	require.NoErrorf(t, err, "генерация uid без метки не должна падать")

	prefix := fmt.Sprintf("%s-%d-", host, os.Getpid())
	assert.Truef(t, strings.HasPrefix(uid, prefix), "uid %q обязан начинаться с %q", uid, prefix)
}

// Случайный суффикс — 4 байта в hex: он различает процессы при
// переиспользовании pid после быстрого рестарта (ADR-0019).
func TestProcessUIDEndsWithRandomHexSuffix(t *testing.T) {
	uid, err := newProcessUID("")
	require.NoError(t, err)

	assert.Regexpf(t, `-[0-9a-f]{8}$`, uid, "uid %q обязан оканчиваться случайными 4 байтами в hex", uid)
}

func TestProcessUIDsDifferBetweenCalls(t *testing.T) {
	first, err := newProcessUID("")
	require.NoError(t, err)
	second, err := newProcessUID("")
	require.NoError(t, err)

	assert.NotEqualf(t, first, second,
		"hostname и pid у двух вызовов одинаковы — различие обязан давать случайный суффикс")
}

// instance_suffix — читаемая метка в дополнение к случайному суффиксу, а не
// его замена: фиксированная метка вместо случайности вернула бы коллизию uid
// при быстром рестарте с тем же pid (ADR-0019, site/content/docs/configuration/params.md).
func TestInstanceSuffixLabelsUIDWithoutDroppingRandomPart(t *testing.T) {
	uid, err := newProcessUID("blue")
	require.NoError(t, err)

	assert.Regexpf(t, `-blue-[0-9a-f]{8}$`, uid,
		"uid %q обязан нести и метку instance_suffix, и случайный суффикс", uid)
}
