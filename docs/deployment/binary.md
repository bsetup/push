# Установка статического бинаря без пакета

Эта процедура для чистой установки на машине с systemd и `useradd`, если DEB не подходит.
Существующую установку так не заменяйте: `install` перезапишет её файлы.

## Подготовить бинарь и исходники

**Из выпуска.** [Скачайте и сверьте](release.md#скачать-и-сверить-файл) статический бинарь
для архитектуры целевой машины (`dpkg --print-architecture`). В той же оболочке `artifact`
и `version` уже заданы. Один раз скачайте архив исходников: из него устанавливаются юнит,
конфигурация и примеры того же тега.

```bash
src=$(mktemp -d "$PWD/bspush-src.XXXXXXXX") &&
  curl -fL "https://github.com/bsetup/push/archive/refs/tags/v$version.tar.gz" -o "$src/source.tar.gz" &&
  tar -xzf "$src/source.tar.gz" --strip-components=1 -C "$src" &&
  binary="$PWD/$artifact"
```

**Из локальной сборки.** Выпуск и тег не нужны. В корне выбранного checkout выполните
`make build/linux` ([сборка](../development/release.md#сборка-пакетов)). Если собирали не
на целевой машине, перенесите на неё бинарь из `dist/` вместе с `build/package/` и `configs/`
из того же checkout, сохранив пути. На целевой машине из корня этого дерева задайте:

```bash
arch=$(dpkg --print-architecture)
src=$PWD
binary="$src/dist/bsetup-pushd-linux-$arch"
```

## Создать пользователя и положить файлы

Если подготовка прошла успешно, выполните блок от root в Bash с путями `binary` и `src`,
полученными выше. Если сменили оболочку, задайте обе переменные заново абсолютными путями.
До создания пользователя или каталогов блок проверит, что все исходные файлы доступны.

```bash
(
  set -eu
  shopt -u nullglob failglob
  : "${binary:?укажите путь к бинарю}" "${src:?укажите каталог исходников}"
  for file in "$binary" "$src/build/package/systemd/bsetup-pushd.service" \
    "$src/build/package/config/config.toml" "$src"/configs/{standalone,single,cluster}.toml \
    "$src"/configs/{conf.d,tenants.d}/*.toml; do
    if ! [ -f "$file" ] || ! [ -r "$file" ] || ! [ -s "$file" ]; then
      printf 'Нет читаемого непустого файла: %s\n' "$file" >&2
      exit 1
    fi
  done

  getent group bsetup-pushd >/dev/null || groupadd --system bsetup-pushd
  getent passwd bsetup-pushd >/dev/null || useradd --system --gid bsetup-pushd --no-create-home \
    --home-dir /nonexistent --shell /usr/sbin/nologin bsetup-pushd
  install -m 0755 "$binary" /usr/bin/bsetup-pushd
  install -m 0644 "$src/build/package/systemd/bsetup-pushd.service" /etc/systemd/system/bsetup-pushd.service
  install -d -m 0755 /etc/bsetup-pushd \
    /usr/share/bsetup-pushd/examples/{conf.d,tenants.d}
  install -m 0640 -o root -g bsetup-pushd \
    "$src/build/package/config/config.toml" /etc/bsetup-pushd/config.toml
  install -d -m 2750 -o root -g bsetup-pushd /etc/bsetup-pushd/{conf.d,tenants.d}
  install -m 0644 "$src"/configs/{standalone,single,cluster}.toml /usr/share/bsetup-pushd/examples/
  install -m 0644 "$src"/configs/conf.d/*.toml /usr/share/bsetup-pushd/examples/conf.d/
  install -m 0644 "$src"/configs/tenants.d/*.toml /usr/share/bsetup-pushd/examples/tenants.d/
  install -d -m 0750 -o bsetup-pushd -g bsetup-pushd /var/lib/bsetup-pushd /var/log/bsetup-pushd
  systemctl daemon-reload
)
```

## Указать ключ и запустить

В `/etc/bsetup-pushd/tenants.d/default.toml` запишите `[[tenant]]`, `id = "default"` и `key` —
ключ существующего портала либо результат `openssl rand -hex 32` для нового. Не выводите ключ
в журнал. Файл должен иметь `0640 root:bsetup-pushd`; новый ключ внесите также в настройки pull.
Проверьте конфигурацию [под пользователем юнита](cli.md#проверка-конфигурации): здесь тот же
юнит и та же раскладка, что в DEB. Затем:

```bash
systemctl enable --now bsetup-pushd
systemctl status bsetup-pushd
journalctl -u bsetup-pushd -n 50 --no-pager
```

На `127.0.0.1:9090/readyz` ожидается HTTP 200. Подключение Bitrix — по
[сценарию портала](portal.md).

Юнит руками ложится в `/etc/systemd/system/`, а не в `/usr/lib/systemd/system/` пакета: первый —
каталог администратора, второй принадлежит пакетному менеджеру. `useradd` из пакета `passwd`, а не
`adduser`: в базовой установке Debian 13 пакета `adduser` нет вовсе, а `passwd` имеет `Priority:
required` и есть в обоих дистрибутивах. Обновление — тот же `install` нового бинаря и `systemctl
restart bsetup-pushd`; `conf.d`, `tenants.d` и `/etc/default` при этом не трогаются.

## Запуск с пресетом из репозитория

Для ручного запуска вне systemd выберите `configs/standalone.toml`, `configs/single.toml`
или `configs/cluster.toml` и внесите настройки своей установки в копию. Подключая nginx,
укажите его адрес в [доверенных прокси](../configuration/params/network.md#security).
Передайте ключ каждого файлового арендатора: например, `BSPUSH_TENANT_DEFAULT_KEY` для
`default` или `BSPUSH_TENANT_PORTAL_A_KEY` для `portal-a`; можно указать `key_file` вместо
ключа. Правила имён — в [справочнике](../configuration/params.md#переменные-окружения).

Задайте `cfg` абсолютным путём к своей копии. В той же оболочке, с доступным `bsetup-pushd`,
проверьте конфигурацию и запустите сервер:

```bash
bsetup-pushd config -config "$cfg"
bsetup-pushd serve -config "$cfg"
```

Проверка должна вернуть «конфигурация корректна»;
она читает файлы TLS, но не открывает слушатели и не проверяет связь с базой. Вторую команду
запускайте только после успешной проверки; следите за журналом старта.
