package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// LoadPair читает пару TLS слушателя — сертификат и ключ — так, как её
// читают проверка конфигурации (config, reload, ExecStartPre), старт serve и
// перечитывание пары по SIGHUP (FR-51, FR-63). Сначала Stat каждого файла:
// FIFO на месте файла пары открытие на чтение ждало бы писателя без срока, и
// подкоманда или горутина перечитывания работающего процесса повисла бы, —
// правило то же, что у файла секрета (key_file.go). Нет файла или он не
// читается — отказ даёт сам tls.LoadX509KeyPair своим текстом, и этот текст
// называет файл. Отказ разбора и сертификат не от этого ключа файлов не
// называют, и к ним отказ дописывает оба пути: причина бывает в любом из двух
// файлов, а отказ видят и подкоманды config и reload (хук certbot), и старт,
// и запись перечитывания. Leaf crypto/tls заполняет всегда: GODEBUG
// x509keypairleaf, который это выключал, удалён в Go 1.27.
func LoadPair(t TLS) (*tls.Certificate, error) {
	for _, file := range []string{t.CertFile, t.KeyFile} {
		if info, err := os.Stat(file); err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s — не обычный файл (%s): пару TLS читают только из обычных файлов",
				file, info.Mode().Type())
		}
	}
	pair, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return nil, err
		}
		return nil, fmt.Errorf("сертификат %s, ключ %s: %w", t.CertFile, t.KeyFile, err)
	}
	return &pair, nil
}
