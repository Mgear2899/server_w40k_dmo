// AOI (Area of Interest) — пространственная хеш-сетка для пакетной рассылки.
//
// Сервер шлёт каждому клиенту раз в 100 мс одно players_state и одно enemies
// (см. Hub.broadcastTick) только по тем игрокам/врагам, что находятся в
// радиусе aoiRadius. Чтобы не сравнивать попарно все N позиций, положения
// складываются в сетки ячеек aoiCellSize; сетка пересобирается с нуля на
// каждый тик рассылки (500 вставок — копейки).
package main

import "math"

// aoiCellSize — размер ячейки сетки (мировые единицы). Мир 300x300 —
// на весь мир приходится примерно сетка 8x8 ячеек.
const aoiCellSize = 40.0

// aoiRadius — радиус интереса игрока: дальше него позиции игроков и врагов
// ему не рассылаются (мир 300x300 — дальние края карты не приходят).
// Переопределяется флагом -aoi.
var aoiRadius = 110.0

// aoiCell — координаты ячейки сетки.
type aoiCell struct {
	x, z int
}

// aoiEntry — содержимое ячейки: индекс записи в снимке + её позиция.
type aoiEntry struct {
	idx  int
	x, z float64
}

// aoiGrid — хеш-сетка «ячейка -> записи». Не потокобезопасна и живёт один тик.
type aoiGrid struct {
	cells map[aoiCell][]aoiEntry
}

// newAOIGrid — пустая сетка (пересобирается на каждый тик рассылки).
func newAOIGrid() *aoiGrid {
	return &aoiGrid{cells: make(map[aoiCell][]aoiEntry)}
}

// insert — положить запись в ячейку по её координатам (x, z).
func (g *aoiGrid) insert(idx int, x, z float64) {
	c := aoiCell{
		x: int(math.Floor(x / aoiCellSize)),
		z: int(math.Floor(z / aoiCellSize)),
	}
	g.cells[c] = append(g.cells[c], aoiEntry{idx: idx, x: x, z: z})
}

// within — индексы записей не далее aoiRadius от точки (x, z) (по плоскости XZ).
//
// Ячеек в каждую сторону берётся ceil(aoiRadius/aoiCellSize) — при 110/40 это
// ±3, то есть 7x7. Одного кольца 3x3 при ячейке 40 м хватает лишь на 40 м от
// позиции игрока (если он у края ячейки), и соседи на дистанции 40..110 м
// терялись бы; после отбора по радиусу лишние записи отсеиваются.
func (g *aoiGrid) within(x, z float64) []int {
	k := int(math.Ceil(aoiRadius / aoiCellSize))
	if k < 1 {
		k = 1
	}
	cx := int(math.Floor(x / aoiCellSize))
	cz := int(math.Floor(z / aoiCellSize))
	r2 := aoiRadius * aoiRadius
	var out []int
	for gx := cx - k; gx <= cx+k; gx++ {
		for gz := cz - k; gz <= cz+k; gz++ {
			for _, e := range g.cells[aoiCell{x: gx, z: gz}] {
				dx := e.x - x
				dz := e.z - z
				if dx*dx+dz*dz <= r2 {
					out = append(out, e.idx)
				}
			}
		}
	}
	return out
}
