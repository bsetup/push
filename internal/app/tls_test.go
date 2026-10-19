package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Слушатель с заданным сертификатом принимает HTTPS (FR-51): в bitrix-env TLS
// терминирует nginx, но узел, принимающий клиентов напрямую, обязан уметь это
// сам.
func TestRunServesHTTPSOnListenerWithTLS(t *testing.T) {
	certFile, keyFile, pool := selfSignedCert(t)

	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS.CertFile = certFile
	cfg.Listeners[0].TLS.KeyFile = keyFile

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	// Без keep-alive по той же причине, что и у testClient: остановке не
	// должно достаться соединение, открытое впрок.
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}
	rq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+address+"/bitrix/sub/", nil)
	require.NoErrorf(t, err, "запрос обязан собираться")

	resp, err := client.Do(rq)
	require.NoErrorf(t, err, "слушатель с сертификатом обязан принимать HTTPS-соединение")
	require.NoError(t, resp.Body.Close())
	assert.NotEqualf(t, http.StatusNotFound, resp.StatusCode, "маршрут подписки обязан обслуживаться и поверх TLS")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Слушатель без сертификата остаётся открытым HTTP: терминирование TLS
// необязательно, в bitrix-env его делает nginx (FR-51).
func TestRunServesPlainHTTPWithoutTLS(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	// Подписка без CHANNEL_ID отвечает 4010 немедленно: тесту нужен признак
	// «маршрут обслуживается по HTTP», а не припаркованный на сорок секунд опрос.
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	assert.Equalf(t, http.StatusBadRequest, probe(t, http.MethodGet, "http://"+address+"/bitrix/sub/"),
		"слушатель без сертификата обязан обслуживать обычный HTTP")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Нечитаемый сертификат — отказ при старте, а не слушатель, отвергающий каждое
// соединение: конфигурация с TLS, который не поднялся, неработоспособна целиком.
func TestRunFailsOnUnreadableCertificate(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS.CertFile = filepath.Join(t.TempDir(), "нет-такого.pem")
	cfg.Listeners[0].TLS.KeyFile = filepath.Join(t.TempDir(), "нет-такого.key")

	err := runWithin(t, cfg)

	require.Errorf(t, err, "нечитаемый сертификат обязан валить старт")
	assert.Containsf(t, err.Error(), "нет-такого.pem", "ошибка обязана называть файл: %v", err)
}

// selfSignedCert выписывает сертификат на 127.0.0.1 и кладёт его парой файлов,
// как это сделал бы эксплуатант. Пул корней возвращается вместе с ними: клиент
// теста проверяет цепочку по-настоящему, а не отключает проверку — иначе тест
// прошёл бы и на слушателе, отдающем что угодно.
func selfSignedCert(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoErrorf(t, err, "ключ сертификата обязан порождаться")

	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "bsetup-pushd-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoErrorf(t, err, "сертификат обязан выписываться")

	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoErrorf(t, err, "приватный ключ обязан кодироваться")
	require.NoError(t, os.WriteFile(keyFile,
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))

	pool = x509.NewCertPool()
	require.Truef(t, pool.AppendCertsFromPEM(certPEM), "выписанный сертификат обязан ложиться в пул корней")
	return certFile, keyFile, pool
}
