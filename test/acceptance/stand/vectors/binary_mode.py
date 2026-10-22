#!/usr/bin/env python3
"""
Проверка бинарного (protobuf) режима без генерации protobuf-классов.

ResponseBatch/Response/OutgoingMessage разбираются минимальным ручным декодером wire-формата:
для проверки совместимости достаточно убедиться, что структура и номера тегов те, что заявлены
в .proto, а поля id/body несут ожидаемые значения.

    docker run --rm --network bitrix-push-lab_lab \
        -v "$PWD/experiments":/x:ro -v "$PWD/config":/cfg:ro \
        python:3.12-slim python /x/binary_mode.py
"""

import hashlib
import hmac
import json
import threading
import time
import urllib.request

BASE = "http://nginx:8895"
with open("/cfg/sub-8010.json", encoding="utf-8") as f:
    KEY = json.load(f)["security"]["key"].encode()

ok_count = fail_count = 0


def check(name, ok, detail=""):
    global ok_count, fail_count
    if ok:
        ok_count += 1
    else:
        fail_count += 1
    print(f"  [{'ОК  ' if ok else 'FAIL'}] {name}")
    if detail:
        for line in str(detail).splitlines():
            print(f"         {line}")


def varint(buf, i):
    val = shift = 0
    while True:
        b = buf[i]
        i += 1
        val |= (b & 0x7F) << shift
        if not b & 0x80:
            return val, i
        shift += 7


def parse(buf):
    """Возвращает {номер_тега: [значения]} для одного protobuf-сообщения."""
    out, i = {}, 0
    while i < len(buf):
        key, i = varint(buf, i)
        field, wire = key >> 3, key & 7
        if wire == 0:
            v, i = varint(buf, i)
        elif wire == 2:
            ln, i = varint(buf, i)
            v, i = buf[i:i + ln], i + ln
        elif wire == 5:
            v, i = int.from_bytes(buf[i:i + 4], "little"), i + 4
        else:
            raise ValueError(f"неподдерживаемый wire type {wire}")
        out.setdefault(field, []).append(v)
    return out


def request(url, data=None, headers=None, timeout=50):
    req = urllib.request.Request(url, data=data, headers=headers or {},
                                 method="POST" if data is not None else "GET")
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return r.status, dict(r.headers), r.read()


def main():
    priv = hashlib.md5(b"binary-test").hexdigest()
    pub = hashlib.md5(b"binary-test-pub").hexdigest()
    sig = hmac.new(KEY, f"{priv}:{pub}".encode(), hashlib.sha1).hexdigest()
    chan = f"{priv}:{pub}.{sig}"

    print("=== Бинарный long-poll: подписка binaryMode=true, публикация текстом ===")
    got = {}

    def subscriber():
        got["res"] = request(f"{BASE}/bitrix/sub/?CHANNEL_ID={chan}&binaryMode=true", timeout=50)

    t = threading.Thread(target=subscriber, daemon=True)
    t.start()
    time.sleep(1.5)

    body = b'{"module_id":"main","command":"binary_probe"}'
    request(f"{BASE}/bitrix/pub/?CHANNEL_ID={priv}", data=body,
            headers={"message-expiry": "600"})
    t.join(timeout=20)

    if "res" not in got:
        check("подписчик получил ответ", False, "таймаут")
        return 1

    status, hdrs, raw = got["res"]
    check("HTTP 200", status == 200)
    check("Content-Type: application/octet-stream",
          hdrs.get("Content-Type") == "application/octet-stream",
          f"фактически: {hdrs.get('Content-Type')}")
    check("тело не в легаси-формате", b"#!NGINXNMS!#" not in raw, f"{raw[:60]!r}")

    # ResponseBatch { repeated Response responses = 1 }
    batch = parse(raw)
    check("ResponseBatch.responses (тег 1) присутствует", 1 in batch,
          f"теги верхнего уровня: {sorted(batch)}")

    # Response { OutgoingMessagesResponse outgoingMessages = 1 }
    resp = parse(batch[1][0])
    check("Response.outgoingMessages (тег 1) присутствует", 1 in resp,
          f"теги Response: {sorted(resp)}")

    # OutgoingMessagesResponse { repeated OutgoingMessage messages = 1 }
    omr = parse(resp[1][0])
    check("OutgoingMessagesResponse.messages (тег 1)", 1 in omr)

    # OutgoingMessage { bytes id=1; string body=2; uint32 expiry=3; fixed32 created=4; Sender sender=5 }
    msg = parse(omr[1][0])
    check("OutgoingMessage.id (тег 1) — ровно 13 байт",
          1 in msg and len(msg[1][0]) == 13,
          f"id = {msg.get(1, [b''])[0].hex()} ({len(msg.get(1, [b''])[0])} байт)")
    check("OutgoingMessage.body (тег 2) равен опубликованному телу",
          2 in msg and msg[2][0] == body, f"body = {msg.get(2, [b''])[0]!r}")
    check("OutgoingMessage.expiry (тег 3) = 600", msg.get(3, [None])[0] == 600,
          f"expiry = {msg.get(3, [None])[0]}")
    check("OutgoingMessage.created (тег 4) — fixed32, похоже на unix-секунды",
          4 in msg and 1_700_000_000 < msg[4][0] < 4_000_000_000,
          f"created = {msg.get(4, [None])[0]}")

    sender = parse(msg[5][0]) if 5 in msg else {}
    check("Sender.type = BACKEND (2) для публикации через /pub/",
          sender.get(1, [None])[0] == 2, f"Sender = {sender}")

    idhex = msg[1][0].hex()
    check("id — 26 hex-символов, все десятичные цифры",
          len(idhex) == 26 and idhex.isdigit(), f"id hex = {idhex}")

    print(f"\nИТОГО: {ok_count}/{ok_count + fail_count} проверок пройдено")
    return 0 if fail_count == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
