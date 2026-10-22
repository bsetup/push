#!/usr/bin/env python3
"""Мутационная проверка тестов: подмена в рабочем коде, которую обязан поймать
хотя бы один тест пакета. Пришла из аудита П11 (docs/plans/02-audit.md).

    python3 -I scripts/mutate/mutate.py <набор> [префикс-id ...]
    make mutate MUTANTS=core IDS="C06 C07 R01"

Набор — имя файла в scripts/mutate/sets/ (core, transport, sabotage) или путь
к своему файлу с тем же списком MUTANTS. Префиксы отбирают мутанты по началу
id; без них прогоняется весь набор.

Мутанты применяются не к рабочему дереву, а к его копии во временном каталоге:
прерванный прогон не должен оставлять подменённый код там, где его закоммитят.
Каждая подмена обязана найтись в файле ровно один раз — иначе мутант «не
применён», и это отдельный исход, а не зелёный и не красный: подмена,
разошедшаяся с кодом, молча ничего не проверяет.

Исходы: KILLED — тест упал; KILLED(timeout) — прогон завис; LIVED — тесты
прошли, это дыра; NOT APPLIED — подмена не нашлась; NOT VIABLE — мутант не
собирается. Код выхода 0 — только если все отобранные мутанты убиты.

    python3 -I scripts/mutate/mutate.py --check     # make mutate/check, в make audit

--check тестов не гоняет: только сверяет, что каждая подмена всех наборов
находится в рабочем дереве ровно один раз. Правка кода, на который нацелен
мутант, иначе молча выключала бы его до следующего полного прогона (шаг 27:
круг исправлений шага 26 так выключил X12 и X26).
"""

import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile

# Наборы мутантов загружаются как модули Python; кеш байт-кода рядом с ними
# в дереве репозитория не нужен.
sys.dont_write_bytecode = True

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))


def load_set(name):
    path = name if name.endswith('.py') else os.path.join(HERE, 'sets', name + '.py')
    spec = importlib.util.spec_from_file_location('mutants', path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.MUTANTS


def copy_tree(dst):
    """Копия файлов рабочего дерева, которые видит git: отслеживаемых и новых,
    но не игнорируемых, — так в прогон попадают и незакоммиченные правки."""
    files = subprocess.run(['git', 'ls-files', '-co', '--exclude-standard', '-z'], cwd=ROOT,
                           capture_output=True, check=True).stdout.decode().split('\0')
    for rel in filter(None, files):
        src = os.path.join(ROOT, rel)
        if not os.path.isfile(src):
            continue
        target = os.path.join(dst, rel)
        os.makedirs(os.path.dirname(target), exist_ok=True)
        shutil.copy2(src, target)


def run_one(work, mutant):
    originals = {}
    try:
        for rel, old, new in mutant['edits']:
            path = os.path.join(work, rel)
            current = open(path, encoding='utf-8').read()
            originals.setdefault(path, current)
            if current.count(old) != 1:
                return 'NOT APPLIED', f'{rel}: подмена найдена {current.count(old)} раз'
            open(path, 'w', encoding='utf-8').write(current.replace(old, new))
        cmd = ['go', 'test', '-count=1', '-timeout', '120s']
        if mutant.get('run'):
            cmd += ['-run', mutant['run']]
        cmd.append('./internal/' + mutant['pkg'])
        try:
            r = subprocess.run(cmd, cwd=work, capture_output=True, text=True, errors='replace', timeout=300)
        except subprocess.TimeoutExpired:
            return 'KILLED(timeout)', ''
        out = r.stdout + r.stderr
        if r.returncode == 0:
            return 'LIVED', ''
        if 'panic: test timed out' in out:
            return 'KILLED(timeout)', ''
        if '[build failed]' in out or '[setup failed]' in out:
            return 'NOT VIABLE', out.strip().splitlines()[-1] if out.strip() else ''
        fails = [line.strip() for line in out.splitlines() if line.strip().startswith('--- FAIL')]
        return 'KILLED', ' '.join(fails[:3])
    finally:
        for path, text in originals.items():
            open(path, 'w', encoding='utf-8').write(text)


def check():
    """Каждая подмена каждого набора находится в рабочем дереве ровно один раз —
    при последовательном применении правок мутанта в памяти, как это делает
    run_one: вторая правка того же файла ищется уже в тексте после первой."""
    bad = 0
    for name in sorted(f[:-3] for f in os.listdir(os.path.join(HERE, 'sets')) if f.endswith('.py')):
        for m in load_set(name):
            texts = {}
            for rel, old, new in m['edits']:
                path = os.path.join(ROOT, rel)
                if rel not in texts:
                    texts[rel] = open(path, encoding='utf-8').read() if os.path.isfile(path) else ''
                count = texts[rel].count(old)
                if count != 1:
                    print(f'mutate: {name}/{m["id"]}: {rel}: подмена найдена {count} раз — мутант не применится',
                          file=sys.stderr)
                    bad += 1
                    break
                texts[rel] = texts[rel].replace(old, new)
    if bad:
        print(f'mutate: неприменимых подмен — {bad}: перенесите мутант на текущий текст кода тем же коммитом',
              file=sys.stderr)
    return 1 if bad else 0


def main(argv):
    if len(argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    if argv[1] == '--check':
        return check()
    mutants = load_set(argv[1])
    prefixes = argv[2:]
    if prefixes:
        mutants = [m for m in mutants if any(m['id'].startswith(p) for p in prefixes)]
        if not mutants:
            print(f'mutate: ни один мутант набора {argv[1]} не начинается с {prefixes}', file=sys.stderr)
            return 2

    work = tempfile.mkdtemp(prefix='bspush-mutate-')
    try:
        copy_tree(work)
        bad = 0
        for m in mutants:
            status, detail = run_one(work, m)
            print(f'{m["id"]}: {status} {detail}'.rstrip(), flush=True)
            if not status.startswith('KILLED'):
                bad += 1
        print(f'итого: {len(mutants) - bad} из {len(mutants)} убиты')
        return 1 if bad else 0
    finally:
        shutil.rmtree(work, ignore_errors=True)


if __name__ == '__main__':
    sys.exit(main(sys.argv))
