// Package analyzer — попиксельное сравнение контрольных скриншотов донора
// и рабочей копии (Шаг 23, steps/23_splitview_visual_regression.md): чистый
// Go (image/png, CGO_ENABLED=0), без внешних зависимостей. Сравнение
// выполняется по площади объединения двух изображений
// max(w1,w2) × max(h1,h2): пиксели вне меньшей картинки автоматически
// считаются расхождением (разница размеров холста — это расхождение).
// Порог допуска — по каждому каналу RGBA отдельно (ChannelTolerance).
package analyzer

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/png"
)

const (
	// DefaultChannelTolerance — допуск по каждому каналу RGBA по умолчанию
	// (из 255): пиксель отличается, если |a-b| > tolerance хотя бы по одному
	// из каналов r/g/b/a.
	DefaultChannelTolerance = 16
	// DefaultMaxDiffPercent — порог прохождения сравнения по умолчанию (%).
	DefaultMaxDiffPercent = 15.0
	// autoSectionHeight — высота автоматически нарезаемых полос, если явные
	// Sections не заданы (px).
	autoSectionHeight = 600
)

// Size — размеры изображения в пикселях.
type Size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// SectionRect — прямоугольник секции сравнения в координатах объединённого
// холста (X, Y — левый верхний угол, Width/Height — размеры, px).
type SectionRect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// SectionDiff — результат сравнения одной секции: число расходящихся и
// всего пикселей (после обрезки по границам объединённого холста) и процент.
type SectionDiff struct {
	SectionRect
	DiffPixels  int     `json:"diff_pixels"`
	TotalPixels int     `json:"total_pixels"`
	Percent     float64 `json:"percent"`
}

// DiffOptions — параметры сравнения. Нулевые ChannelTolerance и
// MaxDiffPercent заменяются значениями по умолчанию.
type DiffOptions struct {
	// ChannelTolerance — допуск по каждому каналу RGBA (0..255); <= 0 →
	// DefaultChannelTolerance.
	ChannelTolerance int
	// Sections — явные секции среза; пусто → автоматическая нарезка полосами
	// autoSectionHeight px по всей ширине объединения. Прямоугольники вне
	// холста обрезаются; секция нулевой площади даёт Percent = 0.
	Sections []SectionRect
	// MaxDiffPercent — порог прохождения (%; <= 0 → DefaultMaxDiffPercent).
	MaxDiffPercent float64
}

// DiffResult — итог сравнения: общий процент расхождения относительно
// площади объединения, вердикт Passed, размеры обеих картинок и срез по
// секциям.
type DiffResult struct {
	DiffPercent    float64       `json:"diff_percent"`
	Passed         bool          `json:"passed"`
	MaxDiffPercent float64       `json:"max_diff_percent"`
	DonorSize      Size          `json:"donor_size"`
	WorkingSize    Size          `json:"working_size"`
	Sections       []SectionDiff `json:"sections"`
}

// ComparePNG декодирует два PNG и считает процент попиксельного расхождения
// по площади объединения (разница размеров считается расхождением) с срезом
// по секциям. Битые/не-PNG данные — ошибка.
func ComparePNG(donorPNG, workingPNG []byte, opts DiffOptions) (DiffResult, error) {
	donor, err := decodePNG(donorPNG, "donor")
	if err != nil {
		return DiffResult{}, err
	}
	working, err := decodePNG(workingPNG, "working")
	if err != nil {
		return DiffResult{}, err
	}
	tol := opts.ChannelTolerance
	if tol <= 0 {
		tol = DefaultChannelTolerance
	}
	if tol > 255 {
		tol = 255
	}
	maxPct := opts.MaxDiffPercent
	if maxPct <= 0 {
		maxPct = DefaultMaxDiffPercent
	}

	donorImg := toNRGBA(donor)
	workingImg := toNRGBA(working)
	donorSize := Size{Width: donor.Bounds().Dx(), Height: donor.Bounds().Dy()}
	workingSize := Size{Width: working.Bounds().Dx(), Height: working.Bounds().Dy()}

	w := max(donorSize.Width, workingSize.Width)
	h := max(donorSize.Height, workingSize.Height)
	result := DiffResult{
		MaxDiffPercent: maxPct,
		DonorSize:      donorSize,
		WorkingSize:    workingSize,
	}
	if w == 0 || h == 0 {
		// вырожденный холст: любое содержимое — расхождение на 100%
		result.DiffPercent = 100
		result.Passed = false
		result.Sections = sectionPercentages(nil, []SectionRect{{X: 0, Y: 0, Width: w, Height: h}}, w, h)
		return result, nil
	}

	// Карта расхождений одним проходом по площади объединения.
	diff := make([]bool, w*h)
	total := 0
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			d := pixelDiffers(donorImg, workingImg, x, y, tol)
			diff[row+x] = d
			if d {
				total++
			}
		}
	}
	result.DiffPercent = 100 * float64(total) / float64(w*h)
	result.Passed = result.DiffPercent <= maxPct

	sections := opts.Sections
	if len(sections) == 0 {
		sections = autoSections(w, h)
	}
	result.Sections = sectionPercentages(diff, sections, w, h)
	return result, nil
}

// autoSections нарезает холст горизонтальными полосами autoSectionHeight px.
func autoSections(w, h int) []SectionRect {
	var out []SectionRect
	for y := 0; y < h; y += autoSectionHeight {
		band := autoSectionHeight
		if y+band > h {
			band = h - y
		}
		out = append(out, SectionRect{X: 0, Y: y, Width: w, Height: band})
	}
	return out
}

// sectionPercentages считает расходящиеся/всего пикселей и процент по каждой
// секции (прямоугольник обрезается по границам холста; нулевая площадь — 0%).
func sectionPercentages(diff []bool, sections []SectionRect, w, h int) []SectionDiff {
	out := make([]SectionDiff, 0, len(sections))
	for _, s := range sections {
		x0, y0 := max(s.X, 0), max(s.Y, 0)
		x1, y1 := min(s.X+s.Width, w), min(s.Y+s.Height, h)
		sd := SectionDiff{SectionRect: s}
		if x1 > x0 && y1 > y0 {
			total := (x1 - x0) * (y1 - y0)
			count := 0
			for y := y0; y < y1; y++ {
				row := y * w
				for x := x0; x < x1; x++ {
					if diff[row+x] {
						count++
					}
				}
			}
			sd.DiffPixels = count
			sd.TotalPixels = total
			sd.Percent = 100 * float64(count) / float64(total)
		}
		out = append(out, sd)
	}
	return out
}

// pixelDiffers сравнивает пиксели (x, y) объединённого холста: пиксель вне
// границ любого из изображений — расхождение; иначе сравнение по каждому
// каналу RGBA с допуском tol.
func pixelDiffers(donor, working *image.NRGBA, x, y, tol int) bool {
	db := donor.Bounds()
	if x < db.Min.X || y < db.Min.Y || x >= db.Max.X || y >= db.Max.Y {
		return true
	}
	wb := working.Bounds()
	if x < wb.Min.X || y < wb.Min.Y || x >= wb.Max.X || y >= wb.Max.Y {
		return true
	}
	d := donor.NRGBAAt(x, y)
	k := working.NRGBAAt(x, y)
	if absInt(int(d.R)-int(k.R)) > tol {
		return true
	}
	if absInt(int(d.G)-int(k.G)) > tol {
		return true
	}
	if absInt(int(d.B)-int(k.B)) > tol {
		return true
	}
	return absInt(int(d.A)-int(k.A)) > tol
}

// toNRGBA нормализует изображение к *image.NRGBA (быстрый путь для уже
// NRGBA; иначе перерисовка через draw — корректная конвертация цветовых
// моделей PNG-декодера).
func toNRGBA(img image.Image) *image.NRGBA {
	if n, ok := img.(*image.NRGBA); ok {
		return n
	}
	b := img.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	return out
}

func decodePNG(data []byte, name string) (image.Image, error) {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("analyzer: decode %s-PNG: %w", name, err)
	}
	return img, nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
