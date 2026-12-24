package packaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const publicDocsRoot = "../../site/content/docs"

// readDoc — документ по пути относительно каталога пакета.
func readDoc(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(name)
	require.NoErrorf(t, err, "документ %s обязан существовать", name)
	return string(body)
}

func readPublicDoc(t *testing.T, name string) string {
	t.Helper()
	return readDoc(t, filepath.Join(publicDocsRoot, name))
}
