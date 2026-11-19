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
	return oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"sub\"]\n" +
		"[listener.tls]\ncert_file=\"" + cert + "\"\nkey_file=\"" + key + "\"\n"
}

// Пара файлов TLS проверяется уже разбором: нечитаемый сертификат иначе
// обнаружился бы только при старте serve, с наполовину поднятыми слушателями.
// Проверка загружает пару целиком, а не только открывает файлы:
// сертификат от другого ключа тоже не работает. Хук certbot видит отказ по
// коду выхода reload, а текст отказа reload пишет в stderr. Текст называет
// слушателя и файлы: при отсутствующем файле этот файл, при сертификате не от
// ключа оба файла пары.
func TestListenerTLSPairIsLoadedByValidator(t *testing.T) {
	cert, key := tlsPair(t)
	otherCert, _ := tlsPair(t)

	_, _, err := Parse([]byte(listenerWithTLS(cert, key)), noEnv)
	require.NoErrorf(t, err, "загружаемая пара обязана приниматься")

	noCert, noKey := filepath.Join(t.TempDir(), "нет.pem"), filepath.Join(t.TempDir(), "нет.key")
	cases := map[string]struct {
		cert, key string
		named     []string // файлы, которые отказ обязан назвать
	}{
		"нет файла сертификата":       {noCert, key, []string{noCert}},
		"нет файла ключа":             {cert, noKey, []string{noKey}},
		"сертификат от другого ключа": {otherCert, key, []string{otherCert, key}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(listenerWithTLS(c.cert, c.key)), noEnv)

			require.Errorf(t, err, "%s: пара обязана отвергаться", name)
			assert.Containsf(t, err.Error(), "listener[0].tls", "отказ обязан называть слушателя: %v", err)
			for _, file := range c.named {
				assert.Containsf(t, err.Error(), file, "%s: отказ называет файл пары %s: %v", name, file, err)
			}
		})
	}
}

// Перечитывание работающим процессом пару слушателя не загружает: её
// перечитывает сам слушатель, своим итогом, и битая пара не отвергает
// арендаторов (FR-63, ADR-0077). Подкоманды config и reload и старт serve
// загружают её: отказ виден хуку certbot по коду reload. Половина пары
// отвергается и перечитыванием: это правка файла конфигурации, а не
// содержимое пары.
func TestReloadEnvLeavesPairToListener(t *testing.T) {
	cert, key := tlsPair(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(file, []byte(listenerWithTLS(cert, key)), 0o600))
	require.NoError(t, os.WriteFile(cert, []byte("не PEM"), 0o600))

	_, _, err := LoadEnv(file, noEnv, nil)
	require.Errorf(t, err, "загрузка config, reload и старта обязана отвергать битую пару")
	assert.Containsf(t, err.Error(), "listener[0].tls", "отказ называет слушателя: %v", err)

	_, _, err = ReloadEnv(file, noEnv, nil)
	require.NoErrorf(t, err, "перечитывание оставляет пару слушателю: %v", err)

	half := oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"127.0.0.1:1\"\nroutes=[\"sub\"]\n" +
		"[listener.tls]\ncert_file=\"" + cert + "\"\n"
	require.NoError(t, os.WriteFile(file, []byte(half), 0o600))
	_, _, err = ReloadEnv(file, noEnv, nil)
	require.Errorf(t, err, "половина пары отвергается и перечитыванием")
	assert.Containsf(t, err.Error(), "tls.cert_file без tls.key_file", "отказ называет половину пары: %v", err)
}
