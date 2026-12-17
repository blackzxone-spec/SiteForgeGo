//go:build tools

// Пакет siteforge (корень модуля) фиксирует зависимости, которые подключаются
// на последующих шагах дорожной карты (browser.go — go-rod, assets.go —
// goquery и т.д.). Тег сборки `tools` исключает файл из обычной сборки,
// но сохраняет импорты в go.mod/go.sum при выполнении `go mod tidy`.
package siteforge

import (
	_ "github.com/PuerkitoBio/goquery"
	_ "github.com/go-rod/rod"
	_ "github.com/sashabaranov/go-openai"
	_ "golang.org/x/crypto/ssh"
)
