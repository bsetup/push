package packaging

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var unitSandbox = map[string]string{
	"NoNewPrivileges":       "yes",
	"CapabilityBoundingSet": "",
	"RestrictSUIDSGID":      "yes",

	"ProtectSystem":  "strict",
	"ProtectHome":    "yes",
	"PrivateTmp":     "yes",
	"PrivateDevices": "yes",
	"UMask":          "0027",

	"ProtectKernelTunables": "yes",
	"ProtectKernelModules":  "yes",
	"ProtectKernelLogs":     "yes",
	"ProtectControlGroups":  "yes",
	"ProtectClock":          "yes",
	"ProtectHostname":       "yes",
	"ProtectProc":           "invisible",

	"RestrictAddressFamilies": "AF_UNIX AF_INET AF_INET6",
	"RestrictNamespaces":      "yes",
	"RestrictRealtime":        "yes",
	"LockPersonality":         "yes",

	"MemoryDenyWriteExecute": "yes",
	"RemoveIPC":              "yes",

	"SystemCallFilter":        "@system-service",
	"SystemCallErrorNumber":   "EPERM",
	"SystemCallArchitectures": "native",
}

func TestUnitSandboxesTheService(t *testing.T) {
	u := readUnit(t)

	for key, want := range unitSandbox {
		got, ok := u["Service"][key]
		if !assert.Truef(t, ok, "песочница: в юните нет %s=%s", key, want) {
			continue
		}
		assert.Equalf(t, []string{want}, got, "песочница: %s", key)
	}
	assert.NotContainsf(t, u["Service"], "ProcSubset",
		"ProcSubset=pid прячет /proc/stat, и коллектор процесса ломает /metrics")
}

func TestUnitHasNoKeyWithoutATest(t *testing.T) {
	tested := map[string]map[string]bool{
		"Unit": {
			"Description": true, "Documentation": true, "After": true, "Wants": true,
			"StartLimitIntervalSec": true, "StartLimitBurst": true,
		},
		"Service": {
			"Type": true, "User": true, "Group": true, "SyslogIdentifier": true,
			"EnvironmentFile": true, "ExecStartPre": true, "ExecStart": true, "ExecReload": true,
			"Restart": true, "RestartSec": true, "TimeoutStopSec": true, "LimitNOFILE": true,
			"StateDirectory": true, "StateDirectoryMode": true, "LogsDirectory": true, "LogsDirectoryMode": true,
			"RuntimeDirectory": true, "RuntimeDirectoryMode": true, "ReadWritePaths": true,
		},
		"Install": {"WantedBy": true},
	}
	for key := range unitSandbox {
		tested["Service"][key] = true
	}

	var untested []string
	for section, keys := range readUnit(t) {
		for key := range keys {
			if !tested[section][key] {
				untested = append(untested, "["+section+"] "+key)
			}
		}
	}
	sort.Strings(untested)
	assert.Emptyf(t, untested, "ключи юнита без смыслового теста: %v", untested)
}

const privilegedPortsDropIn = "# /etc/systemd/system/bsetup-pushd.service.d/privileged-ports.conf"

func TestPrivilegedPortsDropInGrantsOnlyBindService(t *testing.T) {
	const name = "deployment/systemd.md"
	var block string
	for _, b := range fencedBlocks(readPublicDoc(t, name)) {
		if strings.HasPrefix(b, privilegedPortsDropIn+"\n") {
			block = b
		}
	}
	require.NotEmptyf(t, block, "в %s нет блока дроп-ина «%s»", name, privilegedPortsDropIn)

	assert.Equalf(t,
		unit{"Service": {"AmbientCapabilities": {"CAP_NET_BIND_SERVICE"}, "CapabilityBoundingSet": {"CAP_NET_BIND_SERVICE"}}},
		parseUnit(t, strings.NewReader(block)),
		"дроп-ин даёт одно право — открыть порт ниже 1024 — и обе строки нужны: без ограничивающего набора "+
			"пустой CapabilityBoundingSet= юнита не пустил бы и его")
	u := readUnit(t)
	assert.Equalf(t, []string{""}, u["Service"]["CapabilityBoundingSet"], "в юните пакета набор прав пуст")
	assert.NotContainsf(t, u["Service"], "AmbientCapabilities", "юнит пакета права не даёт — его даёт дроп-ин")
}

func TestUnitIdentifiesItselfInTheJournal(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, serviceUser, u.one(t, "Service", "SyslogIdentifier"),
		"journalctl -t bsetup-pushd обязан находить записи сервиса")
	assert.Equalf(t, "file:///usr/share/doc/bsetup-pushd/copyright", u.one(t, "Unit", "Documentation"),
		"Documentation ссылается на файл, который ставит пакет")
	assert.Containsf(t, u.one(t, "Unit", "Description"), "bsetup-pushd", "Description называет сервис")
	assert.Equalf(t, "0750", u.one(t, "Service", "StateDirectoryMode"), "каталог данных не читается посторонними")
	assert.Equalf(t, "0750", u.one(t, "Service", "LogsDirectoryMode"), "каталог журналов не читается посторонними")
}
