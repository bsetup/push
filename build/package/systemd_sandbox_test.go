package packaging

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitSandbox — песочница юнита (без неё systemd-analyze security оценивал
// юнит в 8,3 EXPOSED). Значение — то, что юнит обязан задать; причина
// — почему процессу это не мешает. Что проверяется прогоном под настоящим
// systemd — test/acceptance/deb-lifecycle.sh: сервис стартует, отвечает
// /healthz, /readyz и /metrics, пишет базу SQLite.
var unitSandbox = map[string]string{
	// Привилегий нет и взять их неоткуда: порты по умолчанию — от 1024,
	// setuid-бинарей нет; порт ниже 1024 открывает дроп-ин администратора
	// (NFR-36, TestPrivilegedPortsDropInGrantsOnlyBindService).
	"NoNewPrivileges":       "yes",
	"CapabilityBoundingSet": "",
	"RestrictSUIDSGID":      "yes",
	// Файловая система — только чтение, кроме своих каталогов.
	"ProtectSystem":  "strict",
	"ProtectHome":    "yes",
	"PrivateTmp":     "yes",
	"PrivateDevices": "yes",
	"UMask":          "0027", // база и журналы — 0640, как в таблице deployment.md §2.1
	// Ядро и чужие процессы не видны и не трогаются. ProcSubset=pid не задан
	// сознательно: коллектор процесса Prometheus читает /proc/stat (время
	// загрузки для process_start_time_seconds), и /metrics отвечал бы 500.
	"ProtectKernelTunables": "yes",
	"ProtectKernelModules":  "yes",
	"ProtectKernelLogs":     "yes",
	"ProtectControlGroups":  "yes",
	"ProtectClock":          "yes",
	"ProtectHostname":       "yes",
	"ProtectProc":           "invisible",
	// Сеть — только IP и сокеты Unix (Redis, MySQL, PostgreSQL по сокету).
	"RestrictAddressFamilies": "AF_UNIX AF_INET AF_INET6",
	"RestrictNamespaces":      "yes",
	"RestrictRealtime":        "yes",
	"LockPersonality":         "yes",
	// Go не генерирует код во время работы: страницы W+X ему не нужны.
	"MemoryDenyWriteExecute": "yes",
	"RemoveIPC":              "yes",
	// Системные вызовы — набор системной службы; запрещённый вызов получает
	// EPERM, а не убивает процесс SIGSYS посреди работы.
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

// Каждый ключ юнита держит смысловой тест, а не только цитата в
// docs/deployment.md: цитату правят вместе с юнитом, и подмена проходит
// незамеченной. Ключ вне этого списка — решение без теста.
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

// privilegedPortsDropIn — первая строка блока дроп-ина CAP_NET_BIND_SERVICE в
// docs/deployment.md §2.3: по ней блок находят этот тест и
// test/acceptance/deb-lifecycle.sh, который его исполняет.
const privilegedPortsDropIn = "# /etc/systemd/system/bsetup-pushd.service.d/privileged-ports.conf"

// NFR-36: порт ниже 1024 — дроп-ином администратора, а не расширением юнита.
// В юните права нет: CapabilityBoundingSet= пуст, AmbientCapabilities= не
// задан, — а дроп-ин документа даёт ровно CAP_NET_BIND_SERVICE и ничего
// больше: его копируют на машину как есть, и лишнее право ушло бы туда же.
func TestPrivilegedPortsDropInGrantsOnlyBindService(t *testing.T) {
	var block string
	for _, b := range fencedBlocks(deploymentDoc(t)) {
		if strings.HasPrefix(b, privilegedPortsDropIn+"\n") {
			block = b
		}
	}
	require.NotEmptyf(t, block, "в docs/deployment.md §2.3 нет блока дроп-ина «%s»", privilegedPortsDropIn)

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
