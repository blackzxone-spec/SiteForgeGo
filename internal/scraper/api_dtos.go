package scraper

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// CapturedResponse — сетевой ответ, перехваченный во время загрузки страницы
// (fetch/XHR). Используется для закрытых JSON API доноров (сценарий
// api_hydrated, REVERSE_ENGINEERING.md): типизированный коннектор данных без
// HAR-дампов и внешних инструментов.
type CapturedResponse struct {
	// URL — полный URL запроса.
	URL string `json:"url"`

	// Status — HTTP-код ответа.
	Status int `json:"status"`

	// ContentType — заголовок Content-Type ответа.
	ContentType string `json:"contentType"`

	// Via — способ перехвата: fetch или xhr.
	Via string `json:"via"`

	// Body — тело ответа (обрезается до CapturedBodyLimit символов).
	Body string `json:"body"`
}

// CapturedBodyLimit — потолок размера тела перехваченного ответа (символов);
// дальше тело обрезается с пометкой, чтобы один тяжёлый ответ не съел память.
const CapturedBodyLimit = 2 * 1024 * 1024

// apiCaptureScript — JS-инъекция (EvalOnNewDocument), патчащая window.fetch и
// XMLHttpRequest.prototype до загрузки документа: каждый ответ записывается
// в window.__siteforgeApiCapture. Перехват generic (без знания эндпоинтов
// донора), тела обрезятся до CapturedBodyLimit символов.
const apiCaptureScript = `(() => {
  if (window.__siteforgeApiCapture) return;
  window.__siteforgeApiCapture = [];
  const LIMIT = %d;
  const rec = (url, status, contentType, body, via) => {
    try {
      if (body && body.length > LIMIT) body = body.slice(0, LIMIT) + "…[обрезано]";
      window.__siteforgeApiCapture.push({ url, status, contentType, body, via });
    } catch (e) {}
  };
  const origFetch = window.fetch;
  if (typeof origFetch === "function") {
    window.fetch = function (input, init) {
      const p = origFetch.apply(this, arguments);
      try {
        const url = typeof input === "string" ? input : (input && input.url) || String(input);
        p.then((resp) => {
          try {
            const clone = resp.clone();
            clone.text()
              .then((text) => rec(url, resp.status, resp.headers.get("content-type") || "", text, "fetch"))
              .catch(() => {});
          } catch (e) {}
        }).catch(() => {});
      } catch (e) {}
      return p;
    };
  }
  const origOpen = XMLHttpRequest.prototype.open;
  const origSend = XMLHttpRequest.prototype.send;
  XMLHttpRequest.prototype.open = function (method, url) {
    this.__siteforgeUrl = url;
    return origOpen.apply(this, arguments);
  };
  XMLHttpRequest.prototype.send = function () {
    const xhr = this;
    xhr.addEventListener("load", function () {
      try {
        rec(xhr.__siteforgeUrl || "", xhr.status, xhr.getResponseHeader("content-type") || "", xhr.responseText || "", "xhr");
      } catch (e) {}
    });
    return origSend.apply(xhr, arguments);
  };
})()`

// apiCaptureScriptWithLimit — скрипт перехвата с подставленным лимитом тела.
func apiCaptureScriptWithLimit() string {
	return fmt.Sprintf(apiCaptureScript, CapturedBodyLimit)
}

// parseCapturedResponses разбирает JSON-массив window.__siteforgeApiCapture
// (результат JSON.stringify в странице) в типизированные DTO.
func parseCapturedResponses(raw string) ([]CapturedResponse, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var out []CapturedResponse
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("scraper: разбор перехваченных API-ответов: %w", err)
	}
	return out, nil
}

// safeAPIFileName строит безопасное имя файла для перехваченного ответа:
// путь URL → символы [A-Za-z0-9._-], разделители и прочие символы заменяются
// на «_», последовательности «..» устраняются (защита от path traversal при
// записи в donor/api/), длина ограничивается 80 символами. Пустой/некорректный
// URL даёт «response».
func safeAPIFileName(rawURL string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" && u.Path != "" {
		path = u.Path
	}
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		default:
			return '_'
		}
	}, path)
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", "_")
	}
	name = strings.Trim(name, "_.")
	if len(name) > 80 {
		name = name[:80]
	}
	if name == "" {
		name = "response"
	}
	return name
}
