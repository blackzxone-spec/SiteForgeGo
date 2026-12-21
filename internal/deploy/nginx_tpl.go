package deploy

// nginx_tpl.go — генерация конфига Nginx под домен пользователя (Шаг 28):
// раздача статики из /var/www/<domain>/current, кеширование ассетов,
// security-заголовки, limit_req и проксирование /api/forms/ на
// siteforge-formd. Домен и upstream проверяются строго — защита от
// инъекций в конфиг (перенос строк, ;, скобки, пробелы отсекаются).

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// defaultFormdUpstream — адрес siteforge-formd по умолчанию (cmd/formd:
// дефолт FORMD_ADDR=127.0.0.1:8790).
const defaultFormdUpstream = "127.0.0.1:8790"

// upstreamRe — host:port без пробелов/;/скобок/слэшей (инъекции в конфиг отсекаются).
var upstreamRe = regexp.MustCompile(`^[A-Za-z0-9._-]+:[0-9]{1,5}$`)

// NginxOptions — параметры генерации конфига.
type NginxOptions struct {
	// Domain — канонический домен (те же правила, что и в BuildOptions.Domain).
	Domain string
	// FormdUpstream — host:port siteforge-formd; пусто → defaultFormdUpstream.
	FormdUpstream string
}

// GenerateNginxConfig собирает конфиг server-блока под домен. Директива
// limit_req_zone должна стоять в http{}-контексте — она вынесена до server{}
// и помечена комментарием.
func GenerateNginxConfig(opts NginxOptions) (string, error) {
	domain, err := normalizeDomain(opts.Domain)
	if err != nil {
		return "", err
	}
	up := opts.FormdUpstream
	if up == "" {
		up = defaultFormdUpstream
	}
	if !upstreamRe.MatchString(up) {
		return "", fmt.Errorf("deploy: невалидный upstream formd %q", opts.FormdUpstream)
	}
	port, pErr := strconv.Atoi(up[strings.LastIndex(up, ":")+1:])
	if pErr != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("deploy: невалидный порт upstream %q", opts.FormdUpstream)
	}

	var sb strings.Builder
	sb.WriteString("# Конфиг Nginx для домена " + domain + " (сгенерирован siteforge, Шаг 28).\n")
	sb.WriteString("# Директивы верхнего уровня разместить в http{}-контексте.\n")
	// Имя зоны — per-domain: два домена в одном http{} не дают duplicate zone.
	zone := "sf_forms_" + strings.ReplaceAll(domain, ".", "_")
	// rate=6r/m deliberately мягче лимита formd (5 заявок/10 мин): за reverse-proxy
	// formd видит один IP (127.0.0.1), поэтому реальный per-client лимит здесь;
	// запас защищает от конфликта двух контуров лимитирования.
	sb.WriteString("limit_req_zone $binary_remote_addr zone=" + zone + ":10m rate=6r/m;\n\n")
	sb.WriteString("server {\n")
	sb.WriteString("    listen 80;\n")
	sb.WriteString("    listen [::]:80;\n")
	sb.WriteString("    server_name " + domain + ";\n")
	sb.WriteString("    root /var/www/" + domain + "/current;\n")
	sb.WriteString("    index index.html;\n\n")
	sb.WriteString("    add_header X-Frame-Options \"SAMEORIGIN\" always;\n")
	sb.WriteString("    add_header X-Content-Type-Options \"nosniff\" always;\n")
	sb.WriteString("    add_header Referrer-Policy \"strict-origin-when-cross-origin\" always;\n\n")
	sb.WriteString("    location /api/forms/ {\n")
	sb.WriteString("        limit_req zone=" + zone + " burst=10 nodelay;\n")
	sb.WriteString("        proxy_pass http://" + up + ";\n")
	sb.WriteString("        proxy_set_header Host $host;\n")
	sb.WriteString("        proxy_set_header X-Real-IP $remote_addr;\n")
	sb.WriteString("        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
	sb.WriteString("    }\n\n")
	sb.WriteString("    location ~* \\.(css|js|mjs|png|jpe?g|gif|svg|webp|ico|woff2?)$ {\n")
	sb.WriteString("        expires 30d;\n")
	// add_header в location отменяет наследование server-level — security-
	// заголовки дублируются (иначе на статику они не придут).
	sb.WriteString("        add_header X-Frame-Options \"SAMEORIGIN\" always;\n")
	sb.WriteString("        add_header X-Content-Type-Options \"nosniff\" always;\n")
	sb.WriteString("        add_header Referrer-Policy \"strict-origin-when-cross-origin\" always;\n")
	sb.WriteString("        add_header Cache-Control \"public\" always;\n")
	sb.WriteString("        try_files $uri =404;\n")
	sb.WriteString("    }\n\n")
	sb.WriteString("    location / {\n")
	sb.WriteString("        try_files $uri $uri/ =404;\n")
	sb.WriteString("    }\n")
	sb.WriteString("}\n")
	return sb.String(), nil
}
