package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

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

	// Без keep-alive по той же причине, что и у testClient.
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

func TestRunServesPlainHTTPWithoutTLS(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(runConfig(t, "127.0.0.1:0"), nil, out)
	defer cancel()
	waitStarted(t, out)

	// Без CHANNEL_ID подписка отвечает сразу, не паркуя опрос.
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	assert.Equalf(t, http.StatusBadRequest, probe(t, http.MethodGet, "http://"+address+"/bitrix/sub/"),
		"слушатель без сертификата обязан обслуживать обычный HTTP")

	cancel()
	require.NoError(t, waitDone(t, done))
}

func TestTLSListenerNegotiatesOnlyHTTP11(t *testing.T) {
	certFile, keyFile, pool := selfSignedCert(t)
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS = config.TLS{CertFile: certFile, KeyFile: keyFile}
	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	_, proto := handshake(t, listenerAddress(t, out), "", pool, "h2", "http/1.1")

	assert.Equalf(t, "http/1.1", proto, "h2 не согласуется: слушатель отвечает только по HTTP/1.1")
	cancel()
	require.NoError(t, waitDone(t, done))
}

func TestRunFailsOnUnreadableCertificate(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS.CertFile = filepath.Join(t.TempDir(), "нет-такого.pem")
	cfg.Listeners[0].TLS.KeyFile = filepath.Join(t.TempDir(), "нет-такого.key")

	err := runWithin(t, cfg)

	require.Errorf(t, err, "нечитаемый сертификат обязан валить старт")
	assert.Containsf(t, err.Error(), "нет-такого.pem", "ошибка обязана называть файл: %v", err)
}

func TestRunRefusesMismatchedPairNamingBothFiles(t *testing.T) {
	certFile, _, _ := selfSignedCert(t)
	_, keyFile, _ := selfSignedCert(t)
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners[0].TLS = config.TLS{CertFile: certFile, KeyFile: keyFile}

	err := runWithin(t, cfg)

	require.Errorf(t, err, "сертификат не от ключа обязан валить старт")
	for _, file := range []string{certFile, keyFile} {
		assert.Containsf(t, err.Error(), file, "отказ называет файл пары %s: %v", file, err)
	}
}

func selfSignedCert(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	pair := issuePair(t, 1)
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pair.cert, 0o600))
	require.NoError(t, os.WriteFile(keyFile, pair.key, 0o600))
	return certFile, keyFile, rootsOf(t, pair)
}

// При подключении по IP Go не отправляет SNI.
const tlsHost = "push.test"

type testPair struct {
	cert, key []byte

	serial   string
	notAfter time.Time
}

// Разные сроки сертификатов позволяют различать пары по метрике.
func issuePair(t *testing.T, serial int64) testPair {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoErrorf(t, err, "ключ сертификата обязан порождаться")

	notAfter := time.Now().Add(time.Duration(serial) * time.Hour).Truncate(time.Second)
	template := x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "bsetup-pushd-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{tlsHost},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoErrorf(t, err, "сертификат обязан выписываться")
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoErrorf(t, err, "приватный ключ обязан кодироваться")
	return testPair{
		cert:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		key:      pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		serial:   fmt.Sprintf("%02X", serial),
		notAfter: notAfter,
	}
}

func rootsOf(t *testing.T, pairs ...testPair) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	for _, p := range pairs {
		require.Truef(t, pool.AppendCertsFromPEM(p.cert), "выписанный сертификат обязан ложиться в пул корней")
	}
	return pool
}

// Пустое serverName отключает SNI при подключении по IP.
func handshake(t *testing.T, address, serverName string, roots *x509.CertPool, protos ...string) (string, string) {
	t.Helper()
	state, err := tryHandshake(t.Context(), address, serverName, roots, protos...)
	require.NoErrorf(t, err, "рукопожатие со слушателем %s (SNI %q) обязано проходить", address, serverName)
	return serialOf(state.PeerCertificates[0]), state.NegotiatedProtocol
}

// tryHandshake — handshake без утверждений: им пользуются горутины гонки.
func tryHandshake(ctx context.Context, address, serverName string, roots *x509.CertPool,
	protos ...string,
) (tls.ConnectionState, error) {
	dialer := &tls.Dialer{Config: &tls.Config{
		RootCAs: roots, ServerName: serverName, NextProtos: protos, MinVersion: tls.VersionTLS12,
	}}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer func() { _ = conn.Close() }()
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return tls.ConnectionState{}, fmt.Errorf("соединение %T — не TLS", conn)
	}
	return tc.ConnectionState(), nil
}

func serialOf(cert *x509.Certificate) string {
	return fmt.Sprintf("%02X", cert.SerialNumber)
}
