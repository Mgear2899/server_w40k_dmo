package main

// Инструмент расчёта навмеша — режим -nav серверного бинарника (см. main.go).
// Запуск (из папки server/):
//
//	go run . -nav                        # рельеф + укрытия + пропы из JSON, если есть
//	go run . -db postgres://... -nav     # то же с БД: укрытия/спавны/площадки из таблиц
//	calc_navmesh.bat                     # удобный запуск: сборка + расчёт + пауза
//
// Что делает: строит сетку проходимости из общего с клиентом heightmap
// (world/heightmap.f32), берёт укрытия/спавны/площадки из хранилища (если
// доступно), печатает отчёт по классам ячеек, проверяет каждую точку спавна
// моба и каждую площадку ивента (проходима + есть путь к открытому полю) и
// пишет карту визуализации в world/navmesh.png. Код выхода 0 — расчёт без
// ошибок, 1 — найдены проблемы (удобно для скриптов и CI).

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"time"
)

// navToolPNG — путь к визуализации (относительно рабочей папки server/).
const navToolPNG = "../world/navmesh.png"

// navToolProbe — открытая равнина южнее центральной арены, к которой
// проверяется связность точек (вне зоны укрытий, воды и полосы баз).
const (
	navToolProbeX = 0.0
	navToolProbeZ = 60.0
	navSuggestR   = 60 // радиус кольцевого поиска «куда перенести» (клеток)
)

// runNavTool — полный расчёт навмеша + отчёт. false = есть ошибки (код выхода 1).
func runNavTool(store Storage) bool {
	// 1. Рельеф обязан загрузиться — иначе считать нечего.
	terr := navTerrainGet()
	if terr == nil {
		fmt.Printf("ОШИБКА: heightmap %s не загружен (причина в логе выше)\n", navHeightmapJSON)
		return false
	}

	// 2. Укрытия (world_obstacles) — из хранилища, если доступно.
	var obstacles []NavObstacle
	if store != nil {
		obs, err := store.Obstacles()
		if err != nil {
			log.Printf("навмеш: препятствия не прочитаны (%v) — считаю без укрытий", err)
		} else {
			obstacles = obs
		}
	} else {
		log.Printf("навмеш: хранилище недоступно — считаю без укрытий")
	}
	// 2b. Габариты пропов (деревья, скалы, танки, здания) — из общего файла,
	// который пишет клиентский WorldProps. Без файла — только укрытия.
	propsN := 0
	if props, err := loadPropsObstacles(navWorldFile(navPropsObstaclesJSON)); err != nil {
		log.Printf("навмеш: препятствия пропов не прочитаны (%v) — считаю без них", err)
	} else {
		propsN = len(props)
		obstacles = append(obstacles, props...)
	}

	// 3. Расчёт сетки.
	t0 := time.Now()
	g := newNavGrid(obstacles)
	took := time.Since(t0)

	// 4. Статистика: класс каждой ячейки + что закрыли укрытия + высоты карты.
	var cls [cellSteep + 1]int
	obstacleClosed := 0
	for iz := 0; iz < g.n; iz++ {
		for ix := 0; ix < g.n; ix++ {
			c := g.classify(ix, iz)
			cls[c]++
			if c == cellWalk && !g.walk[iz*g.n+ix] {
				obstacleClosed++
			}
		}
	}
	z0, z1 := g.mapRows()
	minH, maxH := math.Inf(1), math.Inf(-1)
	for iz := z0; iz <= z1; iz++ {
		for ix := 0; ix < g.n; ix++ {
			h := g.hgt[iz*g.n+ix]
			if h < minH {
				minH = h
			}
			if h > maxH {
				maxH = h
			}
		}
	}
	total := float64(g.n * g.n)
	walkable := cls[cellWalk] - obstacleClosed

	fmt.Println("=== Расчёт навмеша (режим -nav) ===")
	fmt.Printf("heightmap : %s + %s — %dx%d, origin %.0f,%.0f, spacing %.1f, water_y %.1f\n",
		navHeightmapJSON, navHeightmapF32, terr.nx, terr.nz,
		terr.originX, terr.originZ, terr.spacing, terr.waterY)
	fmt.Printf("сетка     : %dx%d = %d ячеек, шаг %.1f м, расчёт %v\n",
		g.n, g.n, g.n*g.n, g.step, took.Round(time.Millisecond))
	fmt.Printf("укрытия   : %d боксов (world_obstacles + %d пропов)\n",
		len(obstacles), propsN)
	fmt.Printf("высоты    : от %.2f до %.2f м (в пределах карты 600x500)\n", minH, maxH)
	fmt.Println()
	fmt.Println("классы ячеек (у закрытых — первая сработавшая причина):")
	for c := cellWalk; c <= cellSteep; c++ {
		fmt.Printf("  %-16s %7d  %5.1f%%\n", cellText(c), cls[c], 100*float64(cls[c])/total)
	}
	fmt.Printf("  %-16s %7d  %5.1f%%\n", "закрыто укрытиями", obstacleClosed,
		100*float64(obstacleClosed)/total)
	fmt.Printf("ИТОГО проходимо: %d ячеек (%.1f%% сетки)\n", walkable, 100*float64(walkable)/total)

	// 5. Связность: заливка от открытой равнины (те же правила, что у A*).
	reach := navReach(g)
	if reach != nil {
		reachN := 0
		for _, r := range reach {
			if r {
				reachN++
			}
		}
		fmt.Printf("связность   : от пробы (%.0f,%.0f) достижимо %d ячеек, недостижимо %d (островки)\n",
			navToolProbeX, navToolProbeZ, reachN, walkable-reachN)
	} else {
		fmt.Println("связность   : проба непроходима — проверка связности отключена")
	}

	// 6. Сверка точек с сеткой: спавны мобов и площадки ивентов.
	ok := true
	var spawns, sites [][2]float64
	if store != nil {
		if rows, err := store.MobSpawns(); err != nil {
			log.Printf("навмеш: спавны не прочитаны (%v) — проверка точек пропущена", err)
		} else {
			fmt.Printf("\nспавны мобов (%d) — сверка с сеткой:\n", len(rows))
			bad := 0
			// Для спавна и непроходимость, и изоляция — ошибки (полевой
			// моб обязан гулять по полю и догонять игроков).
			for _, sp := range rows {
				spawns = append(spawns, [2]float64{sp.X, sp.Z})
				if issue, _ := navPointIssue(g, reach, sp.X, sp.Z); issue != "" {
					fmt.Printf("  [ОШИБКА] %-6s (%.0f,%.0f): %s\n", sp.ID, sp.X, sp.Z, issue)
					navPrintSuggest(g, reach, sp.X, sp.Z)
					bad++
				}
			}
			if bad == 0 {
				fmt.Printf("  все %d точек спавна на проходимой связной территории — ок\n", len(rows))
			} else {
				ok = false
			}
		}
		if rows, err := store.EventSites(); err != nil {
			log.Printf("навмеш: площадки ивентов не прочитаны (%v) — проверка пропущена", err)
		} else {
			fmt.Printf("площадки ивентов (%d) — сверка с сеткой:\n", len(rows))
			bad, warn := 0, 0
			for _, s := range rows {
				sites = append(sites, [2]float64{s.X, s.Z})
				issue, hard := navPointIssue(g, reach, s.X, s.Z)
				if issue == "" {
					continue
				}
				if !hard {
					// Изоляция площадки — не ошибка: игроки идут пешком (у
					// воды нет физики), охранники ивента держатся площадки.
					fmt.Printf("  [ВНИМАНИЕ] %-10s (%.0f,%.0f): %s\n", s.ID, s.X, s.Z, issue)
					warn++
					continue
				}
				fmt.Printf("  [ОШИБКА] %-10s (%.0f,%.0f): %s\n", s.ID, s.X, s.Z, issue)
				navPrintSuggest(g, reach, s.X, s.Z)
				bad++
			}
			switch {
			case bad > 0:
				ok = false
			case warn > 0:
				fmt.Printf("  все %d площадок проходимы (связность — см. ВНИМАНИЕ выше)\n", len(rows))
			default:
				fmt.Printf("  все %d площадок проходимы и связаны с полем — ок\n", len(rows))
			}
		}
	}

	// 7. Визуализация: 1 пиксель = ячейка (карта вырезается до 601x501).
	if err := navWritePNG(g, spawns, sites, navToolPNG); err != nil {
		log.Printf("навмеш: PNG не записан: %v", err)
		ok = false
	} else {
		fmt.Printf("\nкарта: %s — 1 пиксель = ячейка\n", navToolPNG)
		fmt.Println("  зелёное — проходимо, красное — закрыто укрытием, синее — вода,")
		fmt.Println("  серое — горы, коричневое — обрывы, фиолетовое — полоса баз,")
		fmt.Println("  магента — спавны мобов, жёлтое — площадки ивентов")
	}

	fmt.Println()
	if ok {
		fmt.Println("ИТОГ: расчёт завершён без ошибок (код выхода 0)")
	} else {
		fmt.Println("ИТОГ: найдены проблемы — см. [ОШИБКА] выше (код выхода 1)")
	}
	return ok
}

// navReach — карта достижимости ячеек от открытой равнины (navToolProbe):
// BFS по тем же правилам соседства, что у A* в findPath — 8 соседей, диагональ
// только если оба ортогональных соседа проходимы (без «срезания углов»).
// nil — сама проба непроходима (проверка связности отключается).
func navReach(g *NavGrid) []bool {
	pix, piz := g.cellOf(navToolProbeX, navToolProbeZ)
	if pix < 0 || pix >= g.n || piz < 0 || piz >= g.n || !g.walk[piz*g.n+pix] {
		return nil
	}
	reach := make([]bool, g.n*g.n)
	queue := make([]int, 0, 4096)
	start := piz*g.n + pix
	reach[start] = true
	queue = append(queue, start)
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		cix := cur % g.n
		ciz := cur / g.n
		for dz := -1; dz <= 1; dz++ {
			for dx := -1; dx <= 1; dx++ {
				if dx == 0 && dz == 0 {
					continue
				}
				nx, nz := cix+dx, ciz+dz
				if nx < 0 || nz < 0 || nx >= g.n || nz >= g.n {
					continue
				}
				ni := nz*g.n + nx
				if !g.walk[ni] || reach[ni] {
					continue
				}
				if dx != 0 && dz != 0 {
					if !g.walk[ciz*g.n+nx] || !g.walk[nz*g.n+cix] {
						continue
					}
				}
				reach[ni] = true
				queue = append(queue, ni)
			}
		}
	}
	return reach
}

// navPointIssue — (причина, жёсткая ли). Жёсткая = точку нужно переносить
// (непроходима: вода/полоса баз/уклон/укрытие). Мягкая = изолирована: для
// площадок ивента это нормально (игроки идут пешком по любому рельефу — у
// покрашенной воды нет физики, охранники держатся своей площадки), а для
// спавна полевого моба — ошибка. reach == nil — связность не проверяется.
func navPointIssue(g *NavGrid, reach []bool, x, z float64) (string, bool) {
	ix, iz := g.cellOf(x, z)
	if !g.walk[iz*g.n+ix] {
		c := g.classify(ix, iz)
		if c == cellWalk {
			return "закрыто укрытием (бокс world_obstacles)", true
		}
		return fmt.Sprintf("ячейка непроходима: %s", cellText(c)), true
	}
	if reach != nil && !reach[iz*g.n+ix] {
		return fmt.Sprintf("нет пути к открытому полю (%.0f,%.0f) — изолирована",
			navToolProbeX, navToolProbeZ), false
	}
	return "", false
}

// navSuggest — ближайшая к (x,z) ячейка, пригодная для переноса: проходима и
// достижима от пробы. Кольцевой поиск по клеткам до navSuggestR.
func navSuggest(g *NavGrid, reach []bool, x, z float64) (float64, float64, bool) {
	ix, iz := g.cellOf(x, z)
	for r := 1; r <= navSuggestR; r++ {
		for dz := -r; dz <= r; dz++ {
			for dx := -r; dx <= r; dx++ {
				// Только клетки кольца радиуса r (max(|dx|,|dz|) == r).
				if dx != r && dx != -r && dz != r && dz != -r {
					continue
				}
				nx, nz := ix+dx, iz+dz
				if nx < 0 || nz < 0 || nx >= g.n || nz >= g.n {
					continue
				}
				ni := nz*g.n + nx
				if !g.walk[ni] {
					continue
				}
				if reach != nil && !reach[ni] {
					continue
				}
				return g.min + float64(nx)*g.step, g.min + float64(nz)*g.step, true
			}
		}
	}
	return 0, 0, false
}

// navPrintSuggest — строка-подсказка «куда перенести» в отчёте.
func navPrintSuggest(g *NavGrid, reach []bool, x, z float64) {
	if sx, sz, ok := navSuggest(g, reach, x, z); ok {
		fmt.Printf("           перенести -> (%.0f,%.0f)\n", sx, sz)
	} else {
		fmt.Printf("           пригодной ячейки в радиусе %d м нет\n", navSuggestR)
	}
}

// cellText — название класса ячейки для отчётов.
func cellText(c cellClass) string {
	switch c {
	case cellWalk:
		return "проходимо"
	case cellOutside:
		return "вне карты"
	case cellMountain:
		return "горы"
	case cellWater:
		return "вода"
	case cellBase:
		return "полоса баз"
	case cellSteep:
		return "уклон/обрыв"
	}
	return "неизвестно"
}

// mapRows — диапазон строк сетки, попадающих в карту (|z| <= navMapHalfZ).
func (g *NavGrid) mapRows() (int, int) {
	z0 := int((-navMapHalfZ - g.min) / g.step)
	z1 := int((navMapHalfZ - g.min) / g.step)
	return z0, z1
}

// navWritePNG — визуализация сетки: цвет по классу ячейки (яркость — по
// высоте), поверх — маркеры спавнов (магентой) и площадок (жёлтым).
func navWritePNG(g *NavGrid, spawns, sites [][2]float64, path string) error {
	z0, z1 := g.mapRows()
	w, h := g.n, z1-z0+1
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	waterY := navWaterY()
	for ry := 0; ry < h; ry++ {
		iz := z0 + ry
		for ix := 0; ix < w; ix++ {
			c := g.classify(ix, iz)
			hh := g.hgt[iz*g.n+ix]
			var col color.RGBA
			switch {
			case c == cellOutside:
				col = color.RGBA{8, 8, 10, 255} // вне карты
			case c == cellWater:
				// Вода: чем глубже, тем темнее синий.
				col = navMix(color.RGBA{40, 110, 230, 255}, color.RGBA{8, 24, 110, 255},
					navClamp((waterY-hh)/8.0))
			case c == cellWalk && !g.walk[iz*g.n+ix]:
				col = color.RGBA{210, 50, 50, 255} // закрыто укрытием
			case c == cellBase:
				col = navShade(color.RGBA{150, 70, 190, 255}, hh) // полоса баз
			case c == cellMountain:
				col = navShade(color.RGBA{155, 155, 160, 255}, hh) // горы
			case c == cellSteep:
				col = navShade(color.RGBA{150, 85, 55, 255}, hh) // обрыв
			default: // cellWalk
				col = navShade(color.RGBA{70, 175, 75, 255}, hh) // проходимо
			}
			img.Set(ix, ry, col)
		}
	}
	navMark(img, g, z0, spawns, color.RGBA{255, 0, 200, 255}) // спавны — магента
	navMark(img, g, z0, sites, color.RGBA{255, 230, 0, 255})  // площадки — жёлтое

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

// navMark — квадратный маркер 3x3 в пикселе точки (world → пиксель карты).
func navMark(img *image.RGBA, g *NavGrid, z0 int, pts [][2]float64, col color.RGBA) {
	b := img.Bounds()
	for _, p := range pts {
		ix, iz := g.cellOf(p[0], p[1])
		ry := iz - z0
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				x, y := ix+dx, ry+dy
				if x >= b.Min.X && x < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
					img.Set(x, y, col)
				}
			}
		}
	}
}

// navClamp — кламп 0..1 для смесей.
func navClamp(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// navMix — линейная смесь двух цветов, t ∈ [0,1].
func navMix(a, b color.RGBA, t float64) color.RGBA {
	t = navClamp(t)
	return color.RGBA{
		R: uint8(float64(a.R)*(1-t) + float64(b.R)*t),
		G: uint8(float64(a.G)*(1-t) + float64(b.G)*t),
		B: uint8(float64(a.B)*(1-t) + float64(b.B)*t),
		A: 255,
	}
}

// navShade — цвет базы с яркостью по высоте (от тёмного на дне до светлого
// на вершинах): карта лежит примерно в [-11, 69] м.
func navShade(base color.RGBA, h float64) color.RGBA {
	k := navClamp((h + 12.0) / 80.0)
	f := 0.45 + 0.8*k // 0.45..1.25
	r := float64(base.R) * f
	gc := float64(base.G) * f
	b := float64(base.B) * f
	clamp255 := func(v float64) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	return color.RGBA{R: clamp255(r), G: clamp255(gc), B: clamp255(b), A: 255}
}
