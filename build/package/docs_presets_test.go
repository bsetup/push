package packaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readDoc — документ из docs/ целиком.
func readDoc(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
	require.NoErrorf(t, err, "документ docs/%s обязан существовать", name)
	return string(body)
}
