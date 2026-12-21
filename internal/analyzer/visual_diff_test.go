package analyzer

// Тесты сравнения PNG (Шаг 23a): детерминированные эталонные изображения
// генерируются в тесте (image/png + bytes.Buffer), без внешних фикстур.

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"testing"
)

// makePNG собирает детерминированный PNG: фон fill, при nonzero rect —
// прямоугольник [x, x+w) × [y, y+h) цветом rectColor.
func makePNG(t *testing.T, w, h int, fill color.NRGBA, rect *SectionRect, rectColor color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, fill)
		}
	}
	if rect != nil {
		for y := rect.Y; y < rect.Y+rect.Height; y++ {
			for x := rect.X; x < rect.X+rect.Width; x++ {
				if x >= 0 && y >= 0 && x < w && y < h {
					img.SetNRGBA(x, y, rectColor)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func near(t *testing.T, got, want float64, eps float64) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Fatalf("percent = %v, ожидалось %v (±%v)", got, want, eps)
	}
}

func TestComparePNGIdentical(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	pngA := makePNG(t, 64, 48, white, nil, white)
	pngB := makePNG(t, 64, 48, white, nil, white)
	res, err := ComparePNG(pngA, pngB, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if res.DiffPercent != 0 {
		t.Fatalf("идентичные картинки: diff_percent = %v, ожидалось 0", res.DiffPercent)
	}
	if !res.Passed {
		t.Fatal("идентичные картинки: Passed = false")
	}
	if res.DonorSize != (Size{64, 48}) || res.WorkingSize != (Size{64, 48}) {
		t.Fatalf("размеры: %+v / %+v", res.DonorSize, res.WorkingSize)
	}
	// Автонарезка: высота 48 < 600 → одна полоса на всю картинку.
	if len(res.Sections) != 1 || res.Sections[0].Percent != 0 {
		t.Fatalf("секции: %+v", res.Sections)
	}
}

func TestComparePNGNoiseWithinTolerance(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	base := makePNG(t, 40, 40, white, nil, white)
	// Шум в пределах допуска: сдвиг каждого канала на ±tolerance.
	tol := DefaultChannelTolerance
	noisy := color.NRGBA{R: uint8(255 - tol), G: uint8(255 - tol), B: uint8(255 - tol), A: 255}
	img := image.NewNRGBA(image.Rect(0, 0, 40, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 40; x++ {
			img.SetNRGBA(x, y, white)
		}
	}
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			img.SetNRGBA(x, y, noisy)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	res, err := ComparePNG(base, buf.Bytes(), DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if res.DiffPercent != 0 {
		t.Fatalf("шум в пределах допуска: diff_percent = %v, ожидалось 0", res.DiffPercent)
	}
	// Один пиксель на 1 выше допуска — уже расхождение.
	over := color.NRGBA{R: uint8(255 - tol - 1), G: 255, B: 255, A: 255}
	img.SetNRGBA(20, 20, over)
	buf.Reset()
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	res2, err := ComparePNG(base, buf.Bytes(), DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	near(t, res2.DiffPercent, 100.0/1600.0, 0.05)
}

func TestComparePNGExactPercent(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	black := color.NRGBA{R: 0, G: 0, B: 0, A: 255}
	donor := makePNG(t, 100, 100, white, nil, white)
	// Известный прямоугольник 10×10 = 100 пикселей из 10000 → ровно 1.0%.
	working := makePNG(t, 100, 100, white, &SectionRect{X: 5, Y: 5, Width: 10, Height: 10}, black)
	res, err := ComparePNG(donor, working, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	near(t, res.DiffPercent, 1.0, 0.05) // точность до 0.1%
	if !res.Passed {
		t.Fatal("1.0% при пороге 15%: Passed = false")
	}
	// Строгий порог: 1.0% > 0.5% → не пройдено.
	res2, err := ComparePNG(donor, working, DiffOptions{MaxDiffPercent: 0.5})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if res2.Passed {
		t.Fatal("1.0% при пороге 0.5%: Passed = true")
	}
	// Кастомный допуск: сдвиг на tol+1 считается, на tol — нет.
	shifted := color.NRGBA{R: uint8(255 - DefaultChannelTolerance - 1), G: 255, B: 255, A: 255}
	workingTol := makePNG(t, 100, 100, white, &SectionRect{X: 0, Y: 0, Width: 4, Height: 4}, shifted)
	res3, err := ComparePNG(donor, workingTol, DiffOptions{ChannelTolerance: DefaultChannelTolerance})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	near(t, res3.DiffPercent, 16.0/10000.0*100.0, 0.01)
}

func TestComparePNGDifferentSizes(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	donor := makePNG(t, 100, 100, white, nil, white)
	working := makePNG(t, 120, 100, white, nil, white)
	res, err := ComparePNG(donor, working, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	// Объединение 120×100 = 12000; расхождение — столбец 20×100 = 2000 → 16.67%.
	near(t, res.DiffPercent, 100.0*2000.0/12000.0, 0.05)
	if res.Passed {
		t.Fatal("16.67% при пороге 15%: Passed = true")
	}
	if res.DonorSize != (Size{100, 100}) || res.WorkingSize != (Size{120, 100}) {
		t.Fatalf("размеры: %+v / %+v", res.DonorSize, res.WorkingSize)
	}
}

func TestComparePNGSections(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	black := color.NRGBA{R: 0, G: 0, B: 0, A: 255}
	donor := makePNG(t, 120, 60, white, nil, white)
	// Нижняя половина (y ∈ [30,60)) чёрная: 3600 из 7200 пикселей → 50%.
	working := makePNG(t, 120, 60, white, &SectionRect{X: 0, Y: 30, Width: 120, Height: 30}, black)
	res, err := ComparePNG(donor, working, DiffOptions{
		Sections: []SectionRect{
			{X: 0, Y: 0, Width: 120, Height: 30},
			{X: 0, Y: 30, Width: 120, Height: 30},
		},
	})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	near(t, res.DiffPercent, 50.0, 0.05)
	if len(res.Sections) != 2 {
		t.Fatalf("секций %d, ожидалось 2", len(res.Sections))
	}
	if res.Sections[0].Percent != 0 || res.Sections[0].TotalPixels != 3600 {
		t.Fatalf("верхняя секция: %+v", res.Sections[0])
	}
	near(t, res.Sections[1].Percent, 100.0, 0.05)
	if res.Sections[1].DiffPixels != 3600 || res.Sections[1].TotalPixels != 3600 {
		t.Fatalf("нижняя секция: %+v", res.Sections[1])
	}
}

func TestComparePNGAutoSectionsAndClamp(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	donor := makePNG(t, 30, 700, white, nil, white)
	working := makePNG(t, 30, 700, white, nil, white)
	res, err := ComparePNG(donor, working, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	// Автонарезка 700 px: полосы 600 + 100.
	if len(res.Sections) != 2 || res.Sections[0].Height != 600 || res.Sections[1].Height != 100 {
		t.Fatalf("автополосы: %+v", res.Sections)
	}
	// Секция за границами холста обрезается до нуля: Percent = 0, TotalPixels = 0.
	res2, err := ComparePNG(donor, working, DiffOptions{
		Sections: []SectionRect{{X: -50, Y: -50, Width: 40, Height: 40}, {X: 100, Y: 100, Width: 10, Height: 10}},
	})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if len(res2.Sections) != 2 {
		t.Fatalf("секций %d, ожидалось 2", len(res2.Sections))
	}
	for i, s := range res2.Sections {
		if s.TotalPixels != 0 || s.Percent != 0 {
			t.Fatalf("секция %d вне холста: %+v", i, s)
		}
	}
	// Частично за границей: секция {20,0,30,700} на ширине 30 → обрезка до 10 px.
	res3, err := ComparePNG(donor, working, DiffOptions{
		Sections: []SectionRect{{X: 20, Y: 0, Width: 30, Height: 700}},
	})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if res3.Sections[0].TotalPixels != 10*700 {
		t.Fatalf("обрезанная секция: %+v", res3.Sections[0])
	}
}

func TestComparePNGBrokenInput(t *testing.T) {
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	good := makePNG(t, 16, 16, white, nil, white)
	cases := map[string][2][]byte{
		"мусор":          {[]byte("не png вовсе"), good},
		"обрезанный png": {good[:len(good)-5], good},
		"второй битый":   {good, []byte{0x89, 'P', 'N', 'G'}},
	}
	for name, pair := range cases {
		if _, err := ComparePNG(pair[0], pair[1], DiffOptions{}); err == nil {
			t.Fatalf("%s: ожидалась ошибка, получена nil", name)
		}
	}
}
