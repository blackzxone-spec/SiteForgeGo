# Шаг 05: Двухпортовый HTTP-сервер и защита от SSRF (IPv4/IPv6 + DNS)

## Цель
Реализовать изолированные серверы API (`8787`) и Preview (`8788`), а также сетевой клиент с полной защитой от SSRF.

## Целевые файлы
- `internal/server/api_server.go`
- `internal/server/preview_server.go`
- `internal/server/ssrf_transport.go`
- `internal/server/security_test.go`

## Требования
- **Сервер API (`127.0.0.1:8787`):**
  - Генерация случайного криптографического токена сессии при старте и передача его в UI.
  - Middleware проверки заголовка `X-SF-Token`, а также валидации `Host` и `Origin` (блокировка межсайтовых запросов).
- **Сервер Preview (`127.0.0.1:8788`):**
  - Отдаёт только статические файлы текущего проекта из `working/` с заголовком `Content-Security-Policy: frame-ancestors http://127.0.0.1:8787`.
- **SSRF-безопасный `http.Client`:**
  - Кастомный `DialContext` с `net.Dialer.Control`, проверяющий IP-адрес после DNS-резолва непосредственно перед TCP-соединением (защита от DNS rebinding и HTTP-редиректов).
  - Блокировка loopback (`127.0.0.0/8`, `::1`), private (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`), link-local (`169.254/16`, `fe80::/10`), multicast и cloud metadata.

## Тесты и приёмка
- Тесты на попытки SSRF (localhost, IPv6 `::1`, `169.254.169.254`, редирект с публичного домена на `127.0.0.1`) и тесты отклонения запросов к API без токена.
