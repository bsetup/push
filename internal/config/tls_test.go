package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tlsPair выписывает самоподписанный сертификат и кладёт его парой файлов —
// так, как их положил бы эксплуатант.
func tlsPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoErrorf(t, err, "ключ сертификата обязан порождаться")
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "bsetup-pushd-config-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoErrorf(t, err, "сертификат обязан выписываться")
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoErrorf(t, err, "приватный ключ обязан кодироваться")

	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

func listenerWithTLS(cert, key string) string {
	return "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"sub\"]\n" +
		"[listener.tls]\ncert_file=\"" + cert + "\"\nkey_file=\"" + key + "\"\n"
}

// Пара файлов TLS проверяется уже разбором: нечитаемый сертификат иначе
// обнаружился бы только при старте serve, с наполовину поднятыми слушателями
// (П8-02). Проверка загружает пару целиком, а не только открывает файлы:
// сертификат от другого ключа тоже не работает.
func TestListenerTLSPairIsLoadedByValidator(t *testing.T) {
	cert, key := tlsPair(t)
	otherCert, _ := tlsPair(t)

	_, _, err := Parse([]byte(listenerWithTLS(cert, key)), noEnv)
	require.NoErrorf(t, err, "загружаемая пара обязана приниматься")

	cases := map[string][2]string{
		"нет файла сертификата":       {filepath.Join(t.TempDir(), "нет.pem"), key},
		"нет файла ключа":             {cert, filepath.Join(t.TempDir(), "нет.key")},
		"сертификат от другого ключа": {otherCert, key},
	}
	for name, pair := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(listenerWithTLS(pair[0], pair[1])), noEnv)

			require.Errorf(t, err, "%s: пара обязана отвергаться", name)
			assert.Containsf(t, err.Error(), "listener[0].tls", "отказ обязан называть слушателя: %v", err)
		})
	}
}
