import json
import os
import sys
from pathlib import Path


# service, target, protocol, host_ip, published ("" denotes an absent key).
PORTS = {
    "single": [
        ("push", 8080, "tcp", "", "8080"),
        ("push", 9010, "tcp", "127.0.0.1", "9010"),
        ("push", 9090, "tcp", "127.0.0.1", "9090"),
    ],
    "ha": [
        ("push-a", 9090, "tcp", "127.0.0.1", "19091"),
        ("push-b", 8080, "tcp", "127.0.0.1", "18082"),
        ("push-b", 9090, "tcp", "127.0.0.1", "19092"),
        ("edge", 8080, "tcp", "127.0.0.1", "18080"),
        ("edge", 9010, "tcp", "127.0.0.1", "19010"),
    ],
}


def write_ports(ports, reset_file, loopback_file):
    services = {}
    for service, target, *_ in ports:
        services.setdefault(service, []).append(target)

    reset = ["services:\n"]
    loopback = ["services:\n"]
    for service, targets in services.items():
        reset.append(f"  {service}:\n    ports: !reset []\n")
        loopback.append(f"  {service}:\n    ports:\n")
        loopback.extend(f'      - "127.0.0.1::{target}"\n' for target in targets)
    Path(reset_file).write_text("".join(reset), encoding="utf-8")
    Path(loopback_file).write_text("".join(loopback), encoding="utf-8")


def fail(message):
    print(f"compose ports: {message}", file=sys.stderr)
    return 1


def invalid_constant(_):
    raise ValueError


def optional_string(port, field):
    if field not in port:
        return ""
    value = port[field]
    if not isinstance(value, str) or not value:
        raise ValueError
    return value


def check_ports(kind, mode):
    try:
        services = json.load(sys.stdin, parse_constant=invalid_constant)["services"]
        actual = []
        for name, service in services.items():
            ports = service.get("ports", [])
            if not isinstance(ports, list):
                raise ValueError
            for port in ports:
                target = port["target"]
                protocol = port["protocol"]
                if type(target) is not int or not isinstance(protocol, str):
                    raise ValueError
                actual.append((name, target, protocol,
                               optional_string(port, "host_ip"),
                               optional_string(port, "published")))

        expected = PORTS[kind]
        if mode == "loopback":
            expected = [(name, target, protocol, "127.0.0.1", "")
                        for name, target, protocol, _, _ in expected]
        if sorted(actual) != sorted(expected):
            return fail("неверная карта портов")
    except (AttributeError, KeyError, OSError, TypeError, ValueError, RecursionError):
        return fail("неверная конфигурация Compose в JSON")

    if mode == "original":
        image = os.environ.get("BSPUSH_IMAGE")
        push_services = ("push",) if kind == "single" else ("push-a", "push-b")
        if not image or any(services[name].get("image") != image for name in push_services):
            return fail("сервис push использует не образ стенда")
    return 0


def main(args):
    if len(args) == 4 and args[0] == "write" and args[1] in PORTS:
        try:
            write_ports(PORTS[args[1]], args[2], args[3])
        except (OSError, ValueError):
            return fail("не удалось записать файлы портов")
        return 0
    if len(args) == 3 and args[0] == "check" and args[1] in PORTS and args[2] in ("original", "loopback"):
        return check_ports(args[1], args[2])
    return fail("ожидается write KIND RESET LOOPBACK или check KIND original|loopback (KIND: single, ha)")


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
