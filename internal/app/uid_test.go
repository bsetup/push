package app

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessUIDStartsWithHostnameAndPid(t *testing.T) {
	host, err := os.Hostname()
	require.NoErrorf(t, err, "os.Hostname обязан работать в тестовом окружении")

	uid, err := newProcessUID("")
	require.NoErrorf(t, err, "генерация uid без метки не должна падать")

	prefix := fmt.Sprintf("%s-%d-", host, os.Getpid())
	assert.Truef(t, strings.HasPrefix(uid, prefix), "uid %q обязан начинаться с %q", uid, prefix)
}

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

func TestInstanceSuffixLabelsUIDWithoutDroppingRandomPart(t *testing.T) {
	uid, err := newProcessUID("blue")
	require.NoError(t, err)

	assert.Regexpf(t, `-blue-[0-9a-f]{8}$`, uid,
		"uid %q обязан нести и метку instance_suffix, и случайный суффикс", uid)
}
