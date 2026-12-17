// Package siteforge — корневой пакет модуля SiteForge Go. Здесь размещается
// вшивание фронтенда: директория web/ находится в корне репозитория, а
// //go:embed видит файлы только своего пакета (cmd/siteforge/ не может
// вшить ../web), поэтому embed-точка живёт в корневом пакете.
package siteforge

import "embed"

// WebFS — встроенный фронтенд. Директива all: включает вшивание всех
// файлов web/ (включая скрытые и подчёркнутые) для будущего web/components/.
//
// Пути относительно корня репозитория: "web/index.html".
//
//go:embed all:web
var WebFS embed.FS
