package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNonCanonicalRoutePathIsRejected(t *testing.T) {
	for _, path := range []string{
		"/bitrix/../pub/",
		"/bitrix/./pub/",
		"/bitrix/pub/..",
		"/bitrix//pub/",
		"//bitrix/pub/",
		"/bitrix/%70ub/",
		`/bitrix\pub/`,
	} {
		t.Run(path, func(t *testing.T) {
			src := oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n[paths]\npub='" + path + "'\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "путь %q неканонический и обязан отклоняться", path)
			assert.Containsf(t, err.Error(), "paths.pub", "отказ обязан называть ключ: %v", err)
		})
	}
}

func TestCanonicalRoutePathIsAccepted(t *testing.T) {
	for _, path := range []string{"/bitrix/pub/", "/.well-known/pub/", "/bitrix/pub.v2/", "/bitrix/pub"} {
		t.Run(path, func(t *testing.T) {
			src := oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n[paths]\npub='" + path + "'\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "канонический путь %q обязан приниматься", path)
		})
	}
}

func TestCheckPathNamesEachDefect(t *testing.T) {
	for path, want := range map[string]string{
		"bitrix/pub/":    "слэша",
		"/bitrix/%2e%2e": "процентное",
		`/bitrix\pub/`:   "обратную",
		"/bitrix//pub/":  "«//»",
		"/bitrix/../":    "«..»",
		"/bitrix/./":     "«.»",
	} {
		err := CheckPath(path)

		require.Errorf(t, err, "путь %q неканонический", path)
		assert.Containsf(t, err.Error(), want, "причина для %q: %v", path, err)
	}
	assert.NoErrorf(t, CheckPath("/bitrix/pub/"), "канонический путь проходит")
}
