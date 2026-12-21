#!/usr/bin/env bash
# build-deb.sh — SiteForge Go (Шаг 29b): сборка siteforge_<ver>_amd64.deb
# для Ubuntu/Debian. Раскладка: /usr/bin/{siteforge,formd} + LICENSE ->
# /usr/share/doc/siteforge/copyright. Бинарники статические (CGO_ENABLED=0,
# -trimpath, -s -w) — без зависимости от glibc хоста. Рабочий каталог
# .debbuild/ в корне репозитория (в .gitignore); итоговый .deb — там же.
# Использование: scripts/build-deb.sh [версия]   (по умолчанию 1.0.0)

set -euo pipefail

VER="${1:-1.0.0}"
ARCH="amd64"
PKG="siteforge"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$ROOT/.debbuild"
STAGE="$WORK/stage"
DEBIAN="$STAGE/DEBIAN"

cd "$ROOT"
rm -rf "$WORK"
mkdir -p "$DEBIAN" "$STAGE/usr/bin" "$STAGE/usr/share/doc/$PKG"

# 1. Статические бинарники обеих входных точек.
for app in siteforge formd; do
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$STAGE/usr/bin/$app" "./cmd/$app"
done
install -m 644 LICENSE "$STAGE/usr/share/doc/$PKG/copyright"

# 2. DEBIAN/control (Maintainer — плейсхолдер без личных данных).
cat > "$DEBIAN/control" <<EOF
Package: $PKG
Version: $VER
Architecture: $ARCH
Maintainer: SiteForge Maintainers <maintainers@localhost>
Description: Site clone localization tool with Deploy Gate and SSH deploy
 SiteForge clones a website, localizes assets, applies a safe AI patcher
 and deploys releases over SSH/SFTP with atomic symlink and rollback.
EOF

# 3. Сборка пакета (root:root во внутренних путях).
dpkg-deb --build --root-owner-group "$STAGE" "$WORK/${PKG}_${VER}_${ARCH}.deb"
echo "deb: $WORK/${PKG}_${VER}_${ARCH}.deb"