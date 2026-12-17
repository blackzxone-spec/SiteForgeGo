package siteforge

import (
	"os"
	"strings"
	"testing"
)

// TestPinnedDependencies фиксирует контракт Шага 01 (steps/01_init_repo.md):
// go-rod/rod, goquery, go-openai и x/crypto закреплены в go.mod как прямые
// зависимости точных версий. Тест защищает пининг от случайного removal
// при последующих `go mod tidy` до момента реального импорта библиотек
// в production-коде (Шаги 07, 08, 13).
func TestPinnedDependencies(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	required := []string{
		"github.com/go-rod/rod",
		"github.com/PuerkitoBio/goquery",
		"github.com/sashabaranov/go-openai",
		"golang.org/x/crypto",
	}
	for _, mod := range required {
		found := false
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, mod+" ") {
				continue
			}
			if strings.Contains(line, "// indirect") {
				t.Errorf("%s: закреплена только как indirect-зависимость", mod)
			}
			found = true
		}
		if !found {
			t.Errorf("%s: зависимость не закреплена в go.mod", mod)
		}
	}
}
