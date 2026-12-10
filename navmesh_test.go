package main

import "testing"

// Замёрзшее озеро (110, 85) — дно ниже уровня воды: ячейка непроходима.
func TestNavLakeBlocked(t *testing.T) {
	g := newNavGrid(nil)
	ix, iz := g.cellOf(110, 85)
	if g.walk[iz*g.n+ix] {
		t.Fatalf("ячейка озера должна быть непроходимой")
	}
	if h := navHeight(110, 85); h >= navWaterY() {
		t.Fatalf("дно озера %.2f должно быть ниже уровня воды %.2f", h, navWaterY())
	}
}

// Полоса баз (|z| >= 150, базы на z=±170) закрыта для мобов.
func TestNavBaseZoneBlocked(t *testing.T) {
	g := newNavGrid(nil)
	for _, p := range [][2]float64{{0, 170}, {0, -170}} {
		ix, iz := g.cellOf(p[0], p[1])
		if g.walk[iz*g.n+ix] {
			t.Fatalf("база (%v,%v) должна быть непроходимой для мобов", p[0], p[1])
		}
	}
}

// Открытая равнина проходима (участок спавна мобов ~ (0,−40)).
func TestNavOpenGroundWalkable(t *testing.T) {
	g := newNavGrid(nil)
	found := false
	for dz := -45; dz <= -35 && !found; dz++ {
		for dx := -6; dx <= 6; dx++ {
			ix, iz := g.cellOf(float64(dx), float64(dz))
			if g.walk[iz*g.n+ix] {
				found = true
				break
			}
		}
	}
	if !found {
		t.Fatalf("на равнине (0,−40) должна быть проходимая ячейка")
	}
}

// Горное кольцо (edge > 0.90) закрыто для мобов: восточные горы и предгорья.
func TestNavMountainBlocked(t *testing.T) {
	g := newNavGrid(nil)
	for _, p := range [][2]float64{{290, 0}, {280, 60}} {
		ix, iz := g.cellOf(p[0], p[1])
		if g.walk[iz*g.n+ix] {
			t.Fatalf("горы (%v,%v) должны быть непроходимыми", p[0], p[1])
		}
	}
}

// Клетки вне карты (|z| > 250) на квадратной сетке 601x601 всегда закрыты.
func TestNavOutsideMapBlocked(t *testing.T) {
	g := newNavGrid(nil)
	for _, p := range [][2]float64{{0, 270}, {0, -270}, {100, 260}} {
		ix, iz := g.cellOf(p[0], p[1])
		if g.walk[iz*g.n+ix] {
			t.Fatalf("вне карты (%v,%v) должно быть непроходимо", p[0], p[1])
		}
	}
}

// A* находит путь между двумя проходимыми точками и путь лежит в сетке.
func TestNavFindPath(t *testing.T) {
	g := newNavGrid(nil)
	pts, ok := g.findPath(0, -40, 40, -15)
	if !ok {
		t.Fatalf("путь (0,−40)->(40,−15) должен существовать")
	}
	if len(pts) == 0 {
		t.Fatalf("путь не должен быть пустым")
	}
	// Все точки пути — проходимые ячейки.
	for _, p := range pts {
		ix, iz := g.cellOf(p.X, p.Z)
		if !g.walk[iz*g.n+ix] {
			t.Fatalf("точка пути (%.1f,%.1f) на непроходимой ячейке", p.X, p.Z)
		}
	}
}

// Препятствие-бокс (укрытие) блокирует свою ячейку, а путь обходит его.
func TestNavObstacleBlocksAndRoutesAround(t *testing.T) {
	// Стена поперёк между (0,−20) и (0,20): бокс 40×1 на x∈[−20,20], z=0.
	wall := NavObstacle{ID: "wall", X: 0, Z: 0, Yaw: 0, SX: 40, SZ: 1,
		MinY: -1, MaxY: 3}
	g := newNavGrid([]NavObstacle{wall})

	// Ячейка внутри стены закрыта.
	ix, iz := g.cellOf(0, 0)
	if g.walk[iz*g.n+ix] {
		t.Fatalf("ячейка внутри препятствия должна быть непроходимой")
	}

	// Путь снизу вверх должен найтись (обход стены через края x=±20).
	pts, ok := g.findPath(0, -20, 0, 20)
	if !ok {
		t.Fatalf("путь вокруг стены должен существовать")
	}
	// Ни одна точка пути не должна попадать внутрь стены.
	for _, p := range pts {
		if wall.containsXZ(p.X, p.Z) {
			t.Fatalf("путь прошёл внутри препятствия: (%.1f,%.1f)", p.X, p.Z)
		}
	}
}

// Центральная ПВП-арена (0,0) плоская — как и площадки баз (0,±170).
func TestNavHeightFlatZones(t *testing.T) {
	for _, p := range [][2]float64{{0, 0}, {0, 170}, {0, -170}} {
		h := navHeight(p[0], p[1])
		if h > 0.01 || h < -0.01 {
			t.Fatalf("точка (%v,%v) должна быть ~0 (плоская зона), получено %.3f",
				p[0], p[1], h)
		}
	}
}
