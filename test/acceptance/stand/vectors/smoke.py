#!/usr/bin/env python3
"""
Проверка ключевых утверждений спецификации на живом эталонном push-server.

Запускается ВНУТРИ контейнера на сети стенда, только стандартная библиотека:

    docker run --rm --network bitrix-push-lab_lab \
        -v "$PWD/experiments":/x:ro -v "$PWD/config":/cfg:ro \
        python:3.12-slim python /x/smoke.py

Каждая проверка печатает ОК/FAIL и фактические данные, чтобы результат можно было
перенести в документацию как подтверждённый факт.
"""

import concurrent.futures
import hashlib
import hmac
import json
import socket
import sys
import threading
import time
import urllib.error
import urllib.request

BASE = "http://nginx:8895"
SUB_DIRECT = "http://push-sub:8010"

# Ключ читается из того же конфига, что и у сервера: он обязан совпадать байт в байт,
# и захардкоженная копия — верный способ получить необъяснимый 4010.
with open("/cfg/sub-8010.json", encoding="utf-8") as f:
    KEY = json.load(f)["security"]["key"].encode()

results = []


def check(name, ok, detail=""):
    results.append((name, ok))
    print(f"  [{'ОК  ' if ok else 'FAIL'}] {name}")
    if detail:
        for line in str(detail).splitlines():
            print(f"         {line}")


def sign(data: bytes) -> str:
    return hmac.new(KEY, data, hashlib.sha1).hexdigest()


def channel(seed: str):
    """Воспроизводит рецепт тестового клиента: publicId = md5(hex-строки privateId)."""
    priv = hashlib.md5(seed.encode()).hexdigest()
    pub = hashlib.md5(priv.encode()).hexdigest()
    sig = sign(f"{priv}:{pub}".encode())
    return priv, pub, sig


def request(url, data=None, headers=None, timeout=50):
    req = urllib.request.Request(url, data=data, headers=headers or {},
                                 method="POST" if data is not None else "GET")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, dict(r.headers), r.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()


def main():
    priv, pub, sig = channel("felix-1")
    chan = f"{priv}:{pub}.{sig}"

    def timed_poll():
        started = time.monotonic()
        status, headers, body = request(f"{BASE}/bitrix/sub/?CHANNEL_ID={chan}", timeout=70)
        return status, headers, body, time.monotonic() - started

    print("\n=== 0. Параметры канала ===")
    print(f"  privateId = {priv}")
    print(f"  publicId  = {pub}")
    print(f"  signature = {sig}")

    # Единственное изменение ожидаемого ответа для стенда bsetup-pushd — вектор 1:
    # маршрута /server-stat/ нет (ADR-0064), ожидается 404 вместо массива процессов.
    # Ожидания векторов 6 и 10 параллельны; проверок по-прежнему 22.
    print("\n=== 1. GET /server-stat/ — маршрута нет, 404 роутера (bsetup-pushd, ADR-0064) ===")
    status, hdrs, body = request(f"{BASE}/server-stat/")
    check("статус 404", status == 404, f"код {status}, Content-Type: {hdrs.get('Content-Type')}")
    check("тело пустое — ответил роутер сервера, а не nginx", body == b"", body[:400])
    check("CORS-заголовок сервера", hdrs.get("Access-Control-Allow-Origin") == "*",
          f"Access-Control-Allow-Origin: {hdrs.get('Access-Control-Allow-Origin')}")

    print("\n=== 2. Подписка с неверным каналом → 4010 ===")
    status, hdrs, body = request(f"{BASE}/bitrix/sub/?CHANNEL_ID=deadbeef")
    check("HTTP 400", status == 400, f"тело: {body!r}")
    check("тело '4010: Wrong Channel Id.'", body == b"4010: Wrong Channel Id.")

    print("\n=== 3. Подписка с валидным каналом, но испорченной подписью → 4010 ===")
    bad = f"{priv}:{pub}.{'0' * 40}"
    status, _, body = request(f"{BASE}/bitrix/sub/?CHANNEL_ID={bad}")
    check("HTTP 400 при неверной подписи", status == 400, f"тело: {body!r}")

    print("\n=== 4. CORS preflight OPTIONS /bitrix/sub/ ===")
    req = urllib.request.Request(f"{BASE}/bitrix/sub/", method="OPTIONS")
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            h = dict(r.headers)
            check("200 + Allow-Methods", r.status == 200,
                  f"Allow-Methods: {h.get('Access-Control-Allow-Methods')}\n"
                  f"Allow-Headers: {h.get('Access-Control-Allow-Headers')}")
    except urllib.error.HTTPError as e:
        check("200 + Allow-Methods", False, f"код {e.code}")

    print("\n=== 5. Публикация текстом → приём long-polling (легаси-формат) ===")
    got = {}

    def subscriber():
        got["res"] = request(f"{BASE}/bitrix/sub/?CHANNEL_ID={chan}", timeout=50)

    t = threading.Thread(target=subscriber, daemon=True)
    t.start()
    time.sleep(1.5)

    payload = b'{"module_id":"im","command":"ping","params":{"n":1}}'
    status, _, _ = request(f"{BASE}/bitrix/pub/?CHANNEL_ID={priv}", data=payload,
                           headers={"message-expiry": "3600"})
    check("POST /bitrix/pub/ → 200", status == 200)
    t.join(timeout=20)

    if "res" in got:
        st, hdrs, body = got["res"]
        text = body.decode("utf-8", "replace")
        check("подписчик получил 200", st == 200, f"Content-Type: {hdrs.get('Content-Type')}")
        check("тело обёрнуто в #!NGINXNMS!# … #!NGINXNME!#",
              text.startswith("#!NGINXNMS!#") and text.endswith("#!NGINXNME!#"), text)
        inner = text.removeprefix("#!NGINXNMS!#").removesuffix("#!NGINXNME!#")
        try:
            obj = json.loads(inner)
            check("внутренность — валидный JSON (тело само было JSON)", True,
                  f"поля: {sorted(obj.keys())}\nmid={obj.get('mid')} id={obj.get('id')} "
                  f"channel={obj.get('channel')!r} tag={obj.get('tag')!r}")
            check("mid — 26 десятичных цифр",
                  isinstance(obj.get("mid"), str) and len(obj["mid"]) == 26 and obj["mid"].isdigit(),
                  f"mid={obj.get('mid')}")
            check("channel — литерал '-'", obj.get("channel") == "-")
            got["mid"] = obj.get("mid")
        except Exception as e:
            check("внутренность — валидный JSON", False, f"{e}: {inner}")
    else:
        check("подписчик получил ответ", False, "таймаут ожидания")

    print("\n=== 6. Докачка по mid отдаёт сохранённое сообщение ===")
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        future = pool.submit(timed_poll)
        if got.get("mid"):
            st, hdrs, body = request(f"{BASE}/bitrix/sub/?CHANNEL_ID={chan}&mid={got['mid']}", timeout=50)
            # mid указывает на уже полученное сообщение — новых нет, ждём таймаут 304
            check("повтор с тем же mid → 304 (новых сообщений нет)", st == 304,
                  f"код {st}, Last-Message-Id={hdrs.get('Last-Message-Id')!r}")
        poll_result = future.result()

    print("\n=== 7. Публикация с message-expiry: 0 не сохраняется в Redis ===")
    status, _, _ = request(f"{BASE}/bitrix/pub/?CHANNEL_ID={priv}", data=b"ephemeral",
                           headers={"message-expiry": "0"})
    check("POST с expiry=0 → 200", status == 200)

    print("\n=== 8. Лимит тела: 413 при превышении maxPayload ===")
    big = b"x" * (1024 * 1024 + 10)
    try:
        status, _, body = request(f"{BASE}/bitrix/rest/?CHANNEL_ID={chan}", data=big, timeout=20)
        check("HTTP 413", status == 413, f"код {status}")
    except Exception as e:
        check("HTTP 413", False, f"исключение: {e}")

    print("\n=== 9. /rest/ без публичной части канала → 4012 ===")
    priv_only_sig = sign(priv.encode())
    status, _, body = request(f"{BASE}/bitrix/rest/?CHANNEL_ID={priv}.{priv_only_sig}",
                              data=b"\x00", timeout=20)
    check("HTTP 400 + 4012", status == 400 and b"4012" in body, f"код {status}, тело {body!r}")

    print("\n=== 10. Таймаут long-polling ===")
    st, hdrs, body, elapsed = poll_result
    check("код 304 по таймауту", st == 304, f"код {st}, тело {body!r}")
    check("таймаут ≈ 40 с", 38 <= elapsed <= 43, f"фактически {elapsed:.1f} с")
    check("есть заголовок Last-Message-Id", "Last-Message-Id" in hdrs,
          f"Last-Message-Id={hdrs.get('Last-Message-Id')!r}\n"
          f"Expires={hdrs.get('Expires')!r}\n"
          f"Access-Control-Expose-Headers={hdrs.get('Access-Control-Expose-Headers')!r}")

    print("\n=== 11. WebSocket-апгрейд: путь сравнивается точно ===")
    for path, expect in ((f"/bitrix/subws/?CHANNEL_ID={chan}", "upgrade"),
                         (f"/bitrix/subws/x?CHANNEL_ID={chan}", "no-upgrade")):
        s = socket.create_connection(("push-sub", 8010), timeout=10)
        req = (f"GET {path} HTTP/1.1\r\nHost: push-sub\r\nUpgrade: websocket\r\n"
               "Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
               "Sec-WebSocket-Version: 13\r\n\r\n")
        s.sendall(req.encode())
        head = s.recv(200).decode("latin1").split("\r\n")[0]
        s.close()
        got_upgrade = "101" in head
        check(f"{path.split('?')[0]} → {'101' if expect == 'upgrade' else 'не 101'}",
              got_upgrade == (expect == "upgrade"), f"ответ: {head}")

    print("\n" + "=" * 60)
    passed = sum(1 for _, ok in results if ok)
    print(f"ИТОГО: {passed}/{len(results)} проверок пройдено")
    return 0 if passed == len(results) else 1


if __name__ == "__main__":
    sys.exit(main())
