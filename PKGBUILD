# Maintainer: blzx <blzx@localhost>
# PKGBUILD — CachyOS/Arch: статические бинарники siteforge и formd.
# Сборка из tarball (-makepkg работает в каталоге с PKGBUILD и tarball'ом;
# tarball создаёт цель `make package` из git HEAD — дерево должно быть закоммичено).
# Секретов и личных путей нет: только go-инструменты из makedepends.

pkgname=siteforge
pkgver=1.0.0
pkgrel=1
pkgdesc="Клонирование сайтов с локализацией, безопасным AI-патчером, Deploy Gate и SSH-деплоем"
arch=('x86_64')
url="https://github.com/blackzxone-spec/siteforge-go"
license=('MIT')
makedepends=('go')
options=('!strip') # бинарники уже stripped флагами -ldflags "-s -w"
source=("siteforge-$pkgver.tar.gz")
sha256sums=('SKIP') # локальный tarball из git archive (make package)

build() {
  cd "siteforge-$pkgver"
  export CGO_ENABLED=0
  export GOFLAGS="-trimpath"
  export GOCACHE="$srcdir/.gocache"
  export GOPATH="$srcdir/.gopath"
  go build -ldflags="-s -w" -o siteforge ./cmd/siteforge
  go build -ldflags="-s -w" -o formd ./cmd/formd
}

package() {
  cd "siteforge-$pkgver"
  install -Dm755 siteforge "$pkgdir/usr/bin/siteforge"
  install -Dm755 formd "$pkgdir/usr/bin/formd"
  install -Dm644 LICENSE "$pkgdir/usr/share/licenses/$pkgname/LICENSE"
}