package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Stat до открытия предотвращает бессрочное ожидание FIFO.
// Ошибки разбора пары не называют файлы, поэтому добавляем оба пути.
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
