package app

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
)

// privilegedPortHint дописывает к отказу открытия адреса подсказку, если
// порт ниже 1024 не открылся за нехваткой прав (EACCES). Юнит пакета
// привилегий не имеет: CapabilityBoundingSet= пуст, AmbientCapabilities= нет
// (NFR-36), и порт 443 прямого TLS или порты сценария изолированных порталов
// ему открывает только дроп-ин администратора (site/content/docs/deployment/systemd.md,
// ADR-0077). Без подсказки «permission denied» от процесса, который по замыслу
// пакета запущен не от root, читался бы как поломка пакета. Прочие отказы и
// порты от 1024 возвращаются как есть: их причина не в отсутствии права.
func privilegedPortHint(address string, err error) error {
	if !errors.Is(err, syscall.EACCES) {
		return err
	}
	_, port, splitErr := net.SplitHostPort(address)
	n, convErr := strconv.Atoi(port)
	if splitErr != nil || convErr != nil || n <= 0 || n >= 1024 {
		return err
	}
	return fmt.Errorf("%w — порт ниже 1024 открывает только право CAP_NET_BIND_SERVICE, а у юнита пакета "+
		"его нет: дайте его дроп-ином AmbientCapabilities=CAP_NET_BIND_SERVICE и "+
		"CapabilityBoundingSet=CAP_NET_BIND_SERVICE (systemctl edit bsetup-pushd; site/content/docs/deployment/systemd.md, "+
		"ADR-0077) или вынесите слушателя на порт от 1024", err)
}
