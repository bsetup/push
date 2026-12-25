# Артефакты опубликованного выпуска

Выберите версию на [GitHub Releases](https://github.com/bsetup/push/releases). Первый публичный
кандидат — [v1.0.0-rc.3](https://github.com/bsetup/push/releases/tag/v1.0.0-rc.3).
Ссылки `latest` ниже работают только после публикации стабильного выпуска: на RC они не
перенаправляют. Файлы конкретной версии доступны по её тегу, например [бинарь RC3 для amd64][rc3].

[rc3]:
  https://github.com/bsetup/push/releases/download/v1.0.0-rc.3/bsetup-pushd-linux-amd64

| Файл | Назначение и платформа |
|---|---|
| [bsetup-pushd-linux-amd64](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd-linux-amd64) | статический бинарь Linux amd64 |
| [bsetup-pushd-linux-arm64](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd-linux-arm64) | статический бинарь Linux arm64 |
| [bsetup-pushd_bookworm_amd64.deb](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd_bookworm_amd64.deb) | Debian 12 amd64 |
| [bsetup-pushd_bookworm_arm64.deb](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd_bookworm_arm64.deb) | Debian 12 arm64 |
| [bsetup-pushd_trixie_amd64.deb](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd_trixie_amd64.deb) | Debian 13 amd64 |
| [bsetup-pushd_trixie_arm64.deb](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd_trixie_arm64.deb) | Debian 13 arm64 |
| [bsetup-pushd-oci.tar](https://github.com/bsetup/push/releases/latest/download/bsetup-pushd-oci.tar) | архив OCI для Linux amd64 и arm64 |
| `bsetup-pushd-linux-amd64.cdx.json` | SBOM CycloneDX для Linux amd64 |
| `bsetup-pushd-linux-arm64.cdx.json` | SBOM CycloneDX для Linux arm64 |
| `THIRD_PARTY_LICENSES` | лицензии вкомпилированных модулей и стандартной библиотеки Go |
| `SHA256SUMS` | контрольные суммы файлов набора |

Статический бинарь не устанавливает службу systemd и её конфигурацию. Для этого используйте
[пакет Debian](debian.md): версия внутри пакета содержит ревизию дистрибутива, например
`1.0.0~rc.3-1~bookworm1`, хотя имя файла выпуска не содержит версию. Имя локально собранного
пакета отличается: оно включает версию dpkg. OCI-архив предназначен для переноса в совместимый
с OCI инструментарий; тот же образ доступен в реестре.

## Скачать и сверить файл

В пустом каталоге выберите тег и файл из таблицы. Например, для Debian 12 amd64:

```bash
tag=v1.0.0-rc.3
artifact=bsetup-pushd_bookworm_amd64.deb
base="https://github.com/bsetup/push/releases/download/$tag"
curl -fLO "$base/SHA256SUMS" && curl -fLO "$base/$artifact" &&
  sha256sum -c --ignore-missing SHA256SUMS
```

Продолжайте только если проверка завершилась успешно и напечатала `OK` напротив именно вашего
файла. `--ignore-missing` пропускает нескачанные артефакты. Суммы проверяют целостность, но не
являются подписью издателя. Берите файл и суммы из одного версионного адреса, а не двумя
независимыми запросами к `latest`. Для DEB вернитесь к шагу 4
[установки пакета](debian.md#установить-пакет) в той же оболочке и каталоге: `artifact` содержит
имя проверенного файла.

## Загрузить образ OCI

Для кандидата используйте версионный тег без `v`:

```bash
docker pull ghcr.io/bsetup/push:1.0.0-rc.3
```

Реестр выбирает между `linux/amd64` и `linux/arm64`. Для строгой фиксации используйте ссылку с
`@sha256:…` и фактическим digest образа. OCI `latest`, как и GitHub `latest`, предназначен только
для наибольшей опубликованной стабильной версии; RC его не продвигает. Версия и коммит видны в
метках `org.opencontainers.image.version` и `org.opencontainers.image.revision`.
[Запуск контейнера и Compose](docker.md) использует выбранный образ.
