# syntax=docker/dockerfile:1
# SiteForge Go (Шаг 29c): минимальный multi-stage образ.
# Стадия builder: статические бинарники (CGO_ENABLED=0, -trimpath, -s -w).
# Финал: scratch + бинарники + CA-сертификаты (исходящий HTTPS донора) +
# LICENSE; секретов и лишних инструментов нет.
FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/siteforge ./cmd/siteforge && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/formd ./cmd/formd

FROM scratch
COPY --from=builder /out/siteforge /out/formd /usr/bin/
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY LICENSE /usr/share/licenses/siteforge/LICENSE
ENTRYPOINT ["/usr/bin/siteforge"]