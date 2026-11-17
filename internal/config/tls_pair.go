package config

import (
	"crypto/tls"
	"fmt"
	"os"
)

// LoadPair читает пару TLS слушателя — сертификат и ключ — так, как её
// читают проверка конфигурации (config, reload, ExecStartPre), старт serve и
// перечитывание пары по SIGHUP (FR-51, FR-63). Сначала Stat каждого файла:
// FIFO на месте файла пары открытие на чтение ждало бы писателя без срока, и
// подкоманда или горутина перечитывания работающего процесса повисла бы, —
// правило то же, что у файла секрета (key_file.go). Нет файла или он не
// читается — отказ даёт сам tls.LoadX509KeyPair своим текстом. Leaf
// crypto/tls заполняет всегда: GODEBUG x509keypairleaf, который это
// выключал, удалён в Go 1.27.
func LoadPair(t TLS) (*tls.Certificate, error) {
	for _, file := range []string{t.CertFile, t.KeyFile} {
		if info, err := os.Stat(file); err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s — не обычный файл (%s): пару TLS читают только из обычных файлов",
				file, info.Mode().Type())
		}
	}
	pair, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		return nil, err
	}
	return &pair, nil
}
