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

// Пара TLS слушателя и её перечитывание по SIGHUP (FR-51, FR-63, ADR-0077).
// Пару рукопожатиям отдаёт держатель через tls.Config.GetCertificate, а
// горутина перечитывания подменяет её атомарно: рукопожатие читает указатель
// без блокировки и подмены не ждёт. Открытое соединение рукопожатие уже прошло
// и доживает на прежней паре. Путь пары — тот, с которым процесс запущен:
// смену пути, как и прочую правку [[listener]], применяет только перезапуск.

// listenerCert — держатель пары одного слушателя. address и paths не меняются;
// current подменяет только горутина перечитывания.
type listenerCert struct {
	// address — listener[].address: метка метрики срока и атрибут записей.
	address string
	paths   config.TLS
	current atomic.Pointer[tls.Certificate]
}

// listenerCerts — держатели пар слушателей процесса по индексу [[listener]];
// nil на месте слушателя без TLS: терминирование TLS необязательно — в
// bitrix-env его выполняет nginx (FR-51). nil-указатель — процесс без
// держателей: перечитывать нечего.
type listenerCerts struct {
	held    []*listenerCert
	metrics *stats.Metrics
	log     *slog.Logger
}

// loadListenerCerts читает пары слушателей с TLS — до открытия адресов:
// слушатель, у которого TLS не поднялся, отвергал бы каждое соединение, и
// такая конфигурация неработоспособна целиком, а не наполовину (FR-51).
// Валидатор уже отверг половину пары, поэтому слушатель без одной из половин —
// это слушатель без TLS.
func loadListenerCerts(cfgs []config.Listener, metrics *stats.Metrics, log *slog.Logger) (*listenerCerts, error) {
	certs := &listenerCerts{held: make([]*listenerCert, len(cfgs)), metrics: metrics, log: log}
	for i, lc := range cfgs {
		if lc.TLS.CertFile == "" || lc.TLS.KeyFile == "" {
			continue
		}
		pair, err := loadPair(lc.TLS)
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

// config — конфигурация TLS слушателя i; nil — слушатель без TLS.
func (c *listenerCerts) config(i int) *tls.Config {
	h := c.held[i]
	if h == nil {
		return nil
	}
	return &tls.Config{
		// Certificates пуст намеренно: при непустом списке crypto/tls зовёт
		// GetCertificate только клиенту с SNI, а клиенту без SNI отдаёт первый
		// элемент списка — пару, прочитанную при старте, а не подменённую.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return h.current.Load(), nil },
		// Только HTTP/1.1, без h2: оригинал отвечает только по HTTP/1.1,
		// WebSocket живёт на перехвате соединения HTTP/1.1, а срок тела и
		// дочитывание отвергнутого тела (ADR-0045) рассчитаны на соединение
		// HTTP/1.1 — в HTTP/2 срок действует на поток, и 408 с
		// Connection: close там иной (ADR-0077, п. 1).
		NextProtos: []string{"http/1.1"},
		// Нижняя граница версии — TLS 1.2. Ключа конфигурации у неё нет:
		// версии ниже небезопасны и в актуальных браузерах отключены, а
		// сертификат в конфиге появляется как раз ради браузера, идущего
		// напрямую.
		MinVersion: tls.VersionTLS12,
	}
}

// reload перечитывает пары всех слушателей с TLS по путям, с которыми процесс
// запущен. fresh — слушатели свежего набора: по ним видно, что путь пары
// сменился; nil — набор не собран, и сверять путь не с чем. Ответ false —
// хоть одна пара не перечитана. Зовёт только горутина перечитывания.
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

// reloadOne перечитывает пару слушателя h. Битая пара оставляет прежнюю:
// отказ — запись error и счётчик; если путь в свежем наборе другой (moved), а
// по прежнему пара не читается, — запись warn «нужен перезапуск»: смену пути
// применяет только он. Прочитанная пара — запись info с номером, сроком и
// признаком подмены; неизменную держатель не подменяет.
func (c *listenerCerts) reloadOne(h *listenerCert, moved bool) bool {
	pair, err := loadPair(h.paths)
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

// moved — в свежем наборе fresh на месте i не этот слушатель — другой адрес
// или слушателей меньше — или у него другая пара. Сверка по месту, а не по
// одному адресу: адрес с портом 0 повторяется. nil — свежего набора нет, и
// путь считается прежним.
func (h *listenerCert) moved(i int, fresh []config.Listener) bool {
	if fresh == nil {
		return false
	}
	return i >= len(fresh) || fresh[i].Address != h.address || fresh[i].TLS != h.paths
}

// loadPair читает пару paths правилами проверки конфигурации
// (config.LoadPair): не обычный файл — отказ, а не чтение без срока, которое
// повесило бы горутину перечитывания. Срок и серийный номер берутся из Leaf —
// он заполнен всегда.
func loadPair(paths config.TLS) (*tls.Certificate, error) {
	pair, err := config.LoadPair(paths)
	if err != nil {
		return nil, fmt.Errorf("пара TLS %s и %s: %w", paths.CertFile, paths.KeyFile, err)
	}
	return pair, nil
}

// serialText — серийный номер так, как его печатает openssl x509 -serial:
// заглавные шестнадцатеричные цифры чётной длины. По нему администратор
// сверяет запись с файлом и с тем, что отдаёт слушатель.
func serialText(cert *x509.Certificate) string {
	digits := strings.ToUpper(cert.SerialNumber.Text(16))
	if len(digits)%2 == 1 {
		digits = "0" + digits
	}
	return digits
}
