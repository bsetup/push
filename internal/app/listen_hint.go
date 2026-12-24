package app

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
)

// Юниту нужны дополнительные привилегии для портов ниже 1024 (ADR-0077).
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
