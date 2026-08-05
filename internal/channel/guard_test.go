package channel

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Критерий готовности шага 2 требует зафиксировать постоянное время сравнения
// (FR-07, NFR-19) статически: сравнение подписи выполняется только через
// hmac.Equal, а ==/bytes.Equal в месте сравнения запрещены. Тест читает
// исходники пакета, чтобы «оптимизация» сравнения упала здесь, а не дожидалась
// ревью.
func TestSignatureComparisonIsConstantTime(t *testing.T) {
	sources := packageSources(t)
	require.NotEmptyf(t, sources, "исходники пакета должны находиться рядом с тестом")

	hmacEqualSeen := false
	// Единственная допустимая форма == рядом со словом sig — проверка на
	// пустую строку: наличие подписи и её сходимость — разные вопросы.
	emptinessOnly := regexp.MustCompile(`==\s*""`)
	sigWithEquals := regexp.MustCompile(`(?i)sig\w*.*==|==.*sig\w*`)

	for name, src := range sources {
		assert.NotContainsf(t, src, "bytes.Equal", "%s: bytes.Equal не является сравнением за постоянное время", name)
		assert.NotContainsf(t, src, "reflect.DeepEqual", "%s: reflect.DeepEqual не сравнивает подписи", name)
		hmacEqualSeen = hmacEqualSeen || strings.Contains(src, "hmac.Equal(")

		for i, line := range strings.Split(src, "\n") {
			if idx := strings.Index(line, "//"); idx >= 0 {
				line = line[:idx]
			}
			if sigWithEquals.MatchString(line) && !emptinessOnly.MatchString(line) {
				t.Errorf("%s:%d: сравнение подписи оператором == запрещено (NFR-19): %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
	assert.Truef(t, hmacEqualSeen, "в пакете обязано существовать сравнение через hmac.Equal")
}

func packageSources(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)

	sources := map[string]string{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		require.NoError(t, err)
		sources[p] = string(src)
	}
	return sources
}

// Секреты не попадают в тексты ошибок (NFR-22), а приватный идентификатор
// канала — эквивалент права на чтение, поэтому и он в ошибках запрещён.
func TestErrorsCarryNeitherKeyNorChannelIDs(t *testing.T) {
	_, err := NewVerifier("md5", []byte(labKey))
	require.Error(t, err)
	assert.NotContainsf(t, err.Error(), labKey, "ключ подписи не должен попадать в ошибку конструктора")

	for _, raw := range []string{
		labPriv,
		labPriv + "." + strings.Repeat("0", 40),
		labPriv + ":" + labPub,
		strings.ToUpper(labPriv),
	} {
		_, err := labVerifier(t).ParseChannelID(raw, true)
		require.Errorf(t, err, "вход %q обязан отвергаться", raw)
		text := err.Error()
		assert.NotContainsf(t, text, labKey, "ключ подписи не должен попадать в ошибку разбора")
		assert.NotContainsf(t, text, labPriv, "приватный идентификатор канала не должен попадать в ошибку")
		assert.NotContainsf(t, text, strings.ToUpper(labPriv), "идентификатор в любом регистре не должен попадать в ошибку")
		assert.NotContainsf(t, text, labPub, "публичный идентификатор канала не должен попадать в ошибку")
	}
}
