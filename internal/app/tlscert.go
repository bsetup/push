package app

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

// address и paths неизменны; current меняет горутина перечитывания.
type listenerCert struct {
	address string
	paths   config.TLS
	current atomic.Pointer[tls.Certificate]
}

// nil в held означает слушатель без TLS.
type listenerCerts struct {
	held    []*listenerCert
	metrics *stats.Metrics
	log     *slog.Logger
}

func loadListenerCerts(cfgs []config.Listener, metrics *stats.Metrics, log *slog.Logger) (*listenerCerts, error) {
	certs := &listenerCerts{held: make([]*listenerCert, len(cfgs)), metrics: metrics, log: log}
	for i, lc := range cfgs {
		if lc.TLS.CertFile == "" || lc.TLS.KeyFile == "" {
			continue
		}
		pair, err := config.LoadPair(lc.TLS)
		if err != nil {
			return nil, fmt.Errorf("слушатель %s: %w", lc.Address, err)
		}
		h := &listenerCert{address: lc.Address, paths: lc.TLS}
		h.current.Store(pair)
		metrics.TLSCertNotAfter(lc.Address, pair.Leaf.NotAfter)
		certs.held[i] = h
	}
	return certs, nil
}

func (c *listenerCerts) config(i int) *tls.Config {
	h := c.held[i]
	if h == nil {
		return nil
	}
	return &tls.Config{
		// Certificates должен быть пуст: иначе клиент без SNI получит старую пару
		// вместо результата GetCertificate (ADR-0077).
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return h.current.Load(), nil },
		// WebSocket и обработка тела рассчитаны на HTTP/1.1 (ADR-0077).
		NextProtos: []string{"http/1.1"},
		MinVersion: tls.VersionTLS12,
	}
}

func (c *listenerCerts) reload(fresh []config.Listener) bool {
	if c == nil {
		return true
	}
	ok := true
	for i, h := range c.held {
		if h != nil && !c.reloadOne(h, h.moved(i, fresh)) {
			ok = false
		}
	}
	return ok
}

func (c *listenerCerts) reloadOne(h *listenerCert, moved bool) bool {
	pair, err := config.LoadPair(h.paths)
	if err != nil {
		c.metrics.TLSReloaded(stats.ReloadRefused)
		attrs := []any{
			slog.String("listener", h.address),
			slog.String("cert_file", h.paths.CertFile),
			slog.String("key_file", h.paths.KeyFile),
			slog.Any("error", err),
		}
		if moved {
			c.log.Warn("пара TLS не перечитана: путь изменён, нужен перезапуск", attrs...)
		} else {
			c.log.Error("пара TLS не перечитана: действует прежняя", attrs...)
		}
		return false
	}
	changed := !slices.EqualFunc(h.current.Load().Certificate, pair.Certificate, bytes.Equal)
	if changed {
		h.current.Store(pair)
	}
	c.metrics.TLSReloaded(stats.ReloadApplied)
	c.metrics.TLSCertNotAfter(h.address, pair.Leaf.NotAfter)
	c.log.Info("пара TLS перечитана",
		slog.String("listener", h.address),
		slog.String("cert_file", h.paths.CertFile),
		slog.String("serial", serialText(pair.Leaf)),
		slog.Time("not_after", pair.Leaf.NotAfter),
		slog.Bool("changed", changed))
	return true
}

// Сверка по месту: адрес с портом 0 может повторяться.
func (h *listenerCert) moved(i int, fresh []config.Listener) bool {
	if fresh == nil {
		return false
	}
	return i >= len(fresh) || fresh[i].Address != h.address || fresh[i].TLS != h.paths
}

// Формат совпадает с openssl x509 -serial для сверки оператором.
func serialText(cert *x509.Certificate) string {
	digits := strings.ToUpper(cert.SerialNumber.Text(16))
	if len(digits)%2 == 1 {
		digits = "0" + digits
	}
	return digits
}
