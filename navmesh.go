// Серверный навмеш (задача «серверная карта как в WoW, NPC ходят по навмешу»).
//
// Принципы Recast/Detour, адаптированные под наш движок (мир = heightmap-файл
// + боксовые препятствия: world_obstacles и экспорт твёрдых пропов
// world/props_obstacles.json): вокселизация рельефа в сетку проходимости (1 м) →
// поиск пути (A*) → движение врагов по путям с обходом препятствий. Сервер
// «понимает» трёхмерную геометрию мира: уклоны, вода, горное кольцо и
// боксы-укрытия блокируют ячейки, мобы не ходят «насквозь» через скалы.
//
// Рельеф читается из ОБЩЕГО с клиентом файла world/heightmap.f32 (+ заголовок
// world/heightmap.json): тот же билейн-сэмпл, что WorldTerrain.height в
// Scripts/world_terrain.gd — серверная сетка бит-в-бит совпадает с рельефом,
// который видит клиент (карта 600x500 через Terrain3D).
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// --- Константы сетки и проходимости (карта 600x500: X ∈ [-300,300], Z ∈ [-250,250])
const (
	navMapHalfX = 300.0 // половина ширины карты (X); сетка квадратная, сторона 600
	navMapHalfZ = 250.0 // половина глубины карты (Z): клетки |z|>250 вне карты — закрыты
	navEdgeMax  = 0.90  // max(|x|/300,|z|/250) выше — горы (в генераторе с edge>0.84), закрыто

	navAgentRadius   = 0.6    // «тело» моба: ячейки в этом радиусе от бокса заблокированы
	navMaxStep       = 1.1    // макс. перепад высот на 1 м между ячейками (обрыв/скала)
	navBaseZone      = 150.0  // полоса баз (|z| >= 150) закрыта для мобов (базы на z=±170)
	navCell          = 1.0    // шаг сетки, м (воксель)
	navAStarMaxNodes = 150000 // лимит просмотренных ячеек A* (защита от зависаний)
	navFallbackWater = -2.0

	// Полный мир: зимняя карта + хвойная карта справа.
	navWorldMinX = -300.0
	navWorldMaxX = 980.0
	navWorldMaxZ = 250.0
	navForestStartX = 300.0  // начало второй (хвойной) земли   // уровень воды, если heightmap не загрузился (страховка)
)

// Путь к общему с клиентом heightmap (рабочая папка сервера — server/).
const (
	navHeightmapJSON      = "../world/heightmap.json"
	navHeightmapF32       = "../world/heightmap.f32"
	navPropsObstaclesJSON = "../world/props_obstacles.json" // дополнительные коллайдеры (опционально)
)

// navWorldFile — найти файл мира независимо от того, откуда запущен сервер.
// Раньше пути вида "../world/heightmap.json" были привязаны к рабочей папке
// server/: запуск из корня проекта или двойной щелчок по .exe давал
// «The system cannot find the path specified». Никаких новых файлов не нужно —
// ищем уже существующий world/ относительно cwd, папки .exe и их родителей.
func navWorldFile(rel string) string {
	base := filepath.Base(rel)
	candidates := []string{rel}
	addBase := func(dir string) {
		if dir == "" {
			return
		}
		candidates = append(candidates,
			filepath.Join(dir, rel),                   // exe/cwd = server/
			filepath.Join(dir, base),                  // exe/cwd = корень проекта
			filepath.Join(dir, "world", base))         // явный world/ рядом
	}
	if exe, err := os.Executable(); err == nil {
		addBase(filepath.Dir(exe))
	}
	if cwd, err := os.Getwd(); err == nil {
		addBase(cwd)
		for d := cwd; ; {
			parent := filepath.Dir(d)
			if parent == d {
				break
			}
			d = parent
			addBase(d)
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if p != rel {
				log.Printf("навмеш: %s найден по пути %s", base, p)
			}
			return p
		}
	}
	return rel // fallback: старое сообщение об ошибке с исходным путём
}

// --- Общий heightmap (тот же файл читает клиент WorldTerrain) ----------------

// navTerrain — загруженный world/heightmap.f32 + заголовок heightmap.json.
type navTerrain struct {
	data             []float32 // row-major [z*nx+x], float32 LE (как в файле)
	nx, nz           int
	spacing          float64
	originX, originZ float64
	waterY           float64 // уровень воды из heightmap.json
}

// loadNavTerrain читает heightmap.json + heightmap.f32 (пути относительно
// рабочей папки сервера — см. navHeightmapJSON/navHeightmapF32).
func loadNavTerrain(jsonPath, dataPath string) (*navTerrain, error) {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return nil, fmt.Errorf("читать %s: %w", jsonPath, err)
	}
	var hdr struct {
		Width   int     `json:"width"`
		Depth   int     `json:"depth"`
		Spacing float64 `json:"spacing"`
		OriginX float64 `json:"origin_x"`
		OriginZ float64 `json:"origin_z"`
		WaterY  float64 `json:"water_y"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, fmt.Errorf("разобрать %s: %w", jsonPath, err)
	}
	if hdr.Width <= 2 || hdr.Depth <= 2 || hdr.Spacing <= 0 {
		return nil, fmt.Errorf("%s: некорректный заголовок (width=%d depth=%d spacing=%g)",
			jsonPath, hdr.Width, hdr.Depth, hdr.Spacing)
	}
	buf, err := os.ReadFile(dataPath)
	if err != nil {
		return nil, fmt.Errorf("читать %s: %w", dataPath, err)
	}
	want := hdr.Width * hdr.Depth * 4
	if len(buf) != want {
		return nil, fmt.Errorf("%s: ожидалось %d байт (%dx%d float32), получено %d",
			dataPath, want, hdr.Width, hdr.Depth, len(buf))
	}
	t := &navTerrain{
		data:    make([]float32, hdr.Width*hdr.Depth),
		nx:      hdr.Width,
		nz:      hdr.Depth,
		spacing: hdr.Spacing,
		originX: hdr.OriginX,
		originZ: hdr.OriginZ,
		waterY:  hdr.WaterY,
	}
	for i := range t.data {
		t.data[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return t, nil
}

// height — билейн-сэмпл, повторяющий WorldTerrain.height (Scripts/world_terrain.gd):
// кламп к границам, 4 ближайшие ячейки, лерп по X, затем по Z. На целочисленных
// координатах (все ячейки сетки) tx=tz=0 — результат бит-в-бит равен значению
// из файла, поэтому серверная сетка совпадает с рельефом, который видит клиент.
func (t *navTerrain) height(x, z float64) float64 {
	fx := math.Min(math.Max((x-t.originX)/t.spacing, 0), float64(t.nx-1))
	fz := math.Min(math.Max((z-t.originZ)/t.spacing, 0), float64(t.nz-1))
	x0 := int(math.Floor(fx))
	z0 := int(math.Floor(fz))
	x1 := x0 + 1
	if x1 > t.nx-1 {
		x1 = t.nx - 1
	}
	z1 := z0 + 1
	if z1 > t.nz-1 {
		z1 = t.nz - 1
	}
	tx := fx - float64(x0)
	tz := fz - float64(z0)
	h00 := float64(t.data[z0*t.nx+x0])
	h10 := float64(t.data[z0*t.nx+x1])
	h01 := float64(t.data[z1*t.nx+x0])
	h11 := float64(t.data[z1*t.nx+x1])
	h0 := h00 + (h10-h00)*tx
	h1 := h01 + (h11-h01)*tx
	return h0 + (h1-h0)*tz
}

var (
	navTerrainOnce sync.Once
	navTerrainVal  *navTerrain
)

// navTerrainGet — ленивая загрузка общего heightmap (один раз на процесс).
// Ошибка логируется один раз; дальше рельеф деградирует до плоского (0).
func navTerrainGet() *navTerrain {
	navTerrainOnce.Do(func() {
		t, err := loadNavTerrain(navWorldFile(navHeightmapJSON), navWorldFile(navHeightmapF32))
		if err != nil {
			log.Printf("навмеш: heightmap не загружен, рельеф плоский (0): %v", err)
			return
		}
		navTerrainVal = t
		log.Printf("навмеш: heightmap %dx%d загружен (origin %.0f,%.0f, spacing %.1f, water_y %.1f)",
			t.nx, t.nz, t.originX, t.originZ, t.spacing, t.waterY)
	})
	return navTerrainVal
}

// navHeight — высота рельефа (x, z) из общего heightmap (точный аналог
// WorldTerrain.height; точность переноса проверяет crosscheck_test.go).
func navHeight(x, z float64) float64 {
	if t := navTerrainGet(); t != nil {
		return t.height(x, z)
	}
	return 0.0 // деградация: файл не прочитан (причина уже залогирована)
}

// navWaterY — уровень воды из heightmap.json (страховка, если файл не загружен).
func navWaterY() float64 {
	if t := navTerrainGet(); t != nil {
		return t.waterY
	}
	return navFallbackWater
}

// --- Препятствия-боксы (укрытия из мира, таблица world_obstacles) ------------

// navObstaclesSignature — хэш набора препятствий. reloadDefs вызывается раз в
// 30 секунд; если world_obstacles и props_obstacles.json не менялись, сетку
// (несколько секунд расчёта) не пересобираем.
func navObstaclesSignature(obstacles []NavObstacle) uint64 {
	h := fnv.New64a()
	for i := range obstacles {
		o := &obstacles[i]
		fmt.Fprintf(h, "%s|%.3f|%.3f|%.3f|%.3f|%.3f|%.3f|%.3f\n",
			o.ID, o.X, o.Z, o.Yaw, o.SX, o.SZ, o.MinY, o.MaxY)
	}
	return h.Sum64()
}

// loadPropsObstacles — необязательный файл наземных габаритов дополнительных
// коллайдеров. Файла может не быть — тогда сервер работает только по рельефу
// и world_obstacles из БД.
func loadPropsObstacles(path string) ([]NavObstacle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Пустой файл (экспорт ещё не сделан) — это не ошибка, а просто «нет пропов»:
	// сервер спокойно ходит только по укрытиям из БД и рельефу.
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var rows []NavObstacle
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("разобрать %s: %w", path, err)
	}
	return rows, nil
}

// NavObstacle — осевой бокс на плоскости XZ (повернут на yaw) с высотным
// диапазоном [MinY, MaxY]. Клетки внутри бокса (с учётом navAgentRadius)
// непроходимы, если его высотный диапазон пересекает полосу шага моба.
type NavObstacle struct {
	ID   string  `json:"id"`
	X    float64 `json:"x"`
	Z    float64 `json:"z"`
	Yaw  float64 `json:"yaw"`   // поворот вокруг Y, радианы
	SX   float64 `json:"sx"`    // полная ширина по локальной X
	SZ   float64 `json:"sz"`    // полная длина по локальной Z
	MinY float64 `json:"min_y"` // низ бокса (мировая высота)
	MaxY float64 `json:"max_y"` // верх бокса (мировая высота)
}

// containsXZ — попадает ли точка (px, pz) внутрь повёрнутого бокса с учётом
// радиуса агента (расширение полуразмеров).
func (o *NavObstacle) containsXZ(px, pz float64) bool {
	dx := px - o.X
	dz := pz - o.Z
	// Поворот на -yaw в локальную СИ бокса.
	c := math.Cos(-o.Yaw)
	s := math.Sin(-o.Yaw)
	lx := dx*c - dz*s
	lz := dx*s + dz*c
	hx := o.SX*0.5 + navAgentRadius
	hz := o.SZ*0.5 + navAgentRadius
	return math.Abs(lx) <= hx && math.Abs(lz) <= hz
}

// --- Сетка проходимости -----------------------------------------------------

// cellClass — класс ячейки: проходима — или почему нет (отчёт режима -nav).
type cellClass byte

const (
	cellWalk     cellClass = iota // проходима
	cellOutside                   // вне карты 600x500 (|z| > 250)
	cellMountain                  // горное кольцо (edge > navEdgeMax)
	cellWater                     // под водой (озеро)
	cellBase                      // полоса баз (|z| >= navBaseZone)
	cellSteep                     // обрыв/скала выше navMaxStep
)

// NavGrid — воксельная сетка мира: проходимость + высота каждой ячейки.
// Сетка квадратная (601x601, origin (-300,-300), шаг 1 м) и покрывает карту
// 600x500 целиком: по Z карта уже (±250), поэтому клетки |z|>250 — вне карты,
// они всегда непроходимы. Высоты берутся из общего heightmap — ячейка (ix,iz)
// навмеша = мировая точка рельефа, поэтому мобы обходят ровно то, что видит
// клиент (Terrain3D).
type NavGrid struct {
	step float64
	min  float64 // левый нижний угол (мировые координаты)
	n    int     // ячеек по каждой оси (квадрат)
	walk []bool  // проходима ли ячейка
	hgt  []float64
}

// classify — класс ячейки (та же логика, что записывается в walk при
// построении). Порядок: вне карты → горы → вода → полоса баз → уклон.
func (g *NavGrid) classify(ix, iz int) cellClass {
	x := g.min + float64(ix)*g.step
	z := g.min + float64(iz)*g.step
	if z < -navMapHalfZ || z > navMapHalfZ {
		return cellOutside // сетка квадратная, а карта 600x500: |z|>250 — вне карты
	}
	edge := math.Max(math.Abs(x)/navMapHalfX, math.Abs(z)/navMapHalfZ)
	if edge > navEdgeMax {
		return cellMountain // горное кольцо (генератор поднимает с edge>0.84)
	}
	if g.hgt[iz*g.n+ix] < navWaterY()+0.3 {
		return cellWater // под водой (озеро)
	}
	if z <= -navBaseZone || z >= navBaseZone {
		return cellBase // полоса баз — для мобов закрыта
	}
	if g.tooSteep(ix, iz) {
		return cellSteep // обрыв/скала выше порога шага
	}
	return cellWalk
}

// newNavGrid — построить сетку из рельефа (общий heightmap) и боксовых препятствий.
func newNavGrid(obstacles []NavObstacle) *NavGrid {
	step := navCell
	n := int(navMapHalfX*2/step) + 1 // 601: квадрат по самой широкой оси (600 м)
	min := -navMapHalfX
	g := &NavGrid{step: step, min: min, n: n,
		walk: make([]bool, n*n), hgt: make([]float64, n*n)}

	// 1. Высота каждой ячейки (вокселизация рельефа из heightmap).
	for iz := 0; iz < n; iz++ {
		for ix := 0; ix < n; ix++ {
			x := min + float64(ix)*step
			z := min + float64(iz)*step
			g.hgt[iz*n+ix] = navHeight(x, z)
		}
	}
	// 2. Проходимость: классификация каждой ячейки (см. classify).
	for iz := 0; iz < n; iz++ {
		for ix := 0; ix < n; ix++ {
			if g.classify(ix, iz) == cellWalk {
				g.walk[iz*n+ix] = true
			}
		}
	}
	// 3. Боксы-препятствия (укрытия) поверх рельефа: блокируем ячейки,
	//    чей центр попадает в XZ-след бокса (с учётом радиуса агента).
	//    Высотный фильтр не нужен: укрытия наземные и стоят на выровненных
	//    площадках рельефа — моб не пройдёт за/под ними.
	for iz := 0; iz < n; iz++ {
		for ix := 0; ix < n; ix++ {
			if !g.walk[iz*n+ix] {
				continue
			}
			x := min + float64(ix)*step
			z := min + float64(iz)*step
			for i := range obstacles {
				if obstacles[i].containsXZ(x, z) {
					g.walk[iz*n+ix] = false
					break
				}
			}
		}
	}
	return g
}

// tooSteep — есть ли среди 4 соседей перепад высот выше navMaxStep (обрыв).
// Считает по «сырым» высотам, чтобы ячейки у самого края скалы тоже закрыть.
func (g *NavGrid) tooSteep(ix, iz int) bool {
	h := g.hgt[iz*g.n+ix]
	dirs := [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}
	for _, d := range dirs {
		nx, nz := ix+d[0], iz+d[1]
		if nx < 0 || nz < 0 || nx >= g.n || nz >= g.n {
			return true // у края сетки — считаем обрывом
		}
		if math.Abs(g.hgt[nz*g.n+nx]-h) > navMaxStep {
			return true
		}
	}
	return false
}

// cellOf — мировые координаты → индексы ячейки (с клампом к границам).
func (g *NavGrid) cellOf(x, z float64) (int, int) {
	ix := int(math.Round((x - g.min) / g.step))
	iz := int(math.Round((z - g.min) / g.step))
	if ix < 0 {
		ix = 0
	}
	if iz < 0 {
		iz = 0
	}
	if ix >= g.n {
		ix = g.n - 1
	}
	if iz >= g.n {
		iz = g.n - 1
	}
	return ix, iz
}

// nearestWalkable — ближайшая проходимая ячейка к точке (для целей у препятствий).
func (g *NavGrid) nearestWalkable(ix, iz int) (int, int, bool) {
	if g.walk[iz*g.n+ix] {
		return ix, iz, true
	}
	for r := 1; r <= 6; r++ {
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
				if g.walk[nz*g.n+nx] {
					return nx, nz, true
				}
			}
		}
	}
	return 0, 0, false
}

// --- A* поиск пути ------------------------------------------------------------

type navPt struct{ X, Y, Z float64 }

// navNode — элемент открытого списка (бинарная куча по f).
type navNode struct {
	idx int
	f   float64
}

type navHeap []navNode

func (h navHeap) Len() int            { return len(h) }
func (h navHeap) Less(i, j int) bool  { return h[i].f < h[j].f }
func (h navHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *navHeap) Push(x interface{}) { *h = append(*h, x.(navNode)) }
func (h *navHeap) Pop() interface{} {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// navScratch — буферы A* (пул, чтобы не аллоцировать 90к-слайсы на каждый запрос).
type navScratch struct {
	g      []float64
	came   []int
	closed []bool
}

var navScratchPool = sync.Pool{
	New: func() interface{} { return &navScratch{} },
}

func acquireScratch(n int) *navScratch {
	s := navScratchPool.Get().(*navScratch)
	if cap(s.g) < n {
		s.g = make([]float64, n)
		s.came = make([]int, n)
		s.closed = make([]bool, n)
	}
	s.g = s.g[:n]
	s.came = s.came[:n]
	s.closed = s.closed[:n]
	for i := range s.closed {
		s.closed[i] = false
	}
	return s
}

func releaseScratch(s *navScratch) { navScratchPool.Put(s) }

// findPath — путь из (sx, sz) в (gx, gz) по сетке (A*, 8 направлений).
// Возвращает точки с мировыми координатами (Y = высота рельефа) и ok=false,
// если пути нет (обрыв/остров). Цели на непроходимой ячейке смещаются к
// ближайшей проходимой.
func (g *NavGrid) findPath(sx, sz, gx, gz float64) ([]navPt, bool) {
	six, siz := g.cellOf(sx, sz)
	gix, giz := g.cellOf(gx, gz)
	six, siz, ok := g.nearestWalkable(six, siz)
	if !ok {
		return nil, false
	}
	gix, giz, ok = g.nearestWalkable(gix, giz)
	if !ok {
		return nil, false
	}
	start := siz*g.n + six
	goal := giz*g.n + gix
	if start == goal {
		return []navPt{{X: gx, Y: g.hgt[goal], Z: gz}}, true
	}

	scr := acquireScratch(g.n * g.n)
	defer releaseScratch(scr)
	inf := math.Inf(1)
	for i := range scr.g {
		scr.g[i] = inf
		scr.came[i] = -1
	}
	heap := &navHeap{}
	*heap = (*heap)[:0]
	scr.g[start] = 0
	heap.Push(navNode{idx: start, f: g.heur(six, siz, gix, giz)})

	gxw := g.min + float64(gix)*g.step
	gzw := g.min + float64(giz)*g.step
	explored := 0
	found := false
	for heap.Len() > 0 {
		cur := heap.Pop().(navNode)
		if scr.closed[cur.idx] {
			continue
		}
		scr.closed[cur.idx] = true
		explored++
		if cur.idx == goal {
			found = true
			break
		}
		if explored > navAStarMaxNodes {
			break
		}
		cix := cur.idx % g.n
		ciz := cur.idx / g.n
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
				if !g.walk[ni] || scr.closed[ni] {
					continue
				}
				// Диагональ без «срезания» углов: оба ортогональных соседа проходимы.
				if dx != 0 && dz != 0 {
					if !g.walk[ciz*g.n+nx] || !g.walk[nz*g.n+cix] {
						continue
					}
				}
				stepCost := g.step
				if dx != 0 && dz != 0 {
					stepCost = g.step * math.Sqrt2
				}
				// Небольшой штраф за перепад высот (предпочитаем ровные тропы).
				stepCost += math.Abs(g.hgt[ni]-g.hgt[cur.idx]) * 0.5
				tg := scr.g[cur.idx] + stepCost
				if tg < scr.g[ni] {
					scr.g[ni] = tg
					scr.came[ni] = cur.idx
					heap.Push(navNode{idx: ni, f: tg + g.heur(nx, nz, gix, giz)})
				}
			}
		}
	}
	if !found {
		return nil, false
	}
	// Реконструкция: goal -> start, затем разворот.
	var cells []int
	for c := goal; c != -1; c = scr.came[c] {
		cells = append(cells, c)
		if c == start {
			break
		}
	}
	// cells идёт от цели к началу — разворачиваем.
	pts := make([]navPt, 0, len(cells))
	for i := len(cells) - 1; i >= 0; i-- {
		c := cells[i]
		cx := c % g.n
		cz := c / g.n
		pts = append(pts, navPt{
			X: g.min + float64(cx)*g.step,
			Y: g.hgt[c],
			Z: g.min + float64(cz)*g.step,
		})
	}
	// Последнюю точку поднимаем точно к цели (более плавный подход).
	pts[len(pts)-1] = navPt{X: gxw, Y: g.hgt[goal], Z: gzw}
	pts = smoothPath(g, pts)
	return pts, true
}

// heur — эвристика октильного расстояния (A*).
func (g *NavGrid) heur(x1, z1, x2, z2 int) float64 {
	dx := math.Abs(float64(x1 - x2))
	dz := math.Abs(float64(z1 - z2))
	// Октильное расстояние (диагональ min, прямая max).
	return g.step * (math.Max(dx, dz) + (math.Sqrt2-1)*math.Min(dx, dz))
}

// smoothPath — «струнное» упрощение: убираем точки, между которыми есть
// прямая видимость (line-of-sight по ячейкам) — путь становится плавнее.
func smoothPath(g *NavGrid, pts []navPt) []navPt {
	if len(pts) <= 2 {
		return pts
	}
	out := make([]navPt, 0, len(pts))
	i := 0
	out = append(out, pts[0])
	for i < len(pts)-1 {
		// Ищем самую дальнюю точку с прямой видимостью.
		best := i + 1
		for j := len(pts) - 1; j > i+1; j-- {
			if g.lineWalkable(pts[i], pts[j]) {
				best = j
				break
			}
		}
		out = append(out, pts[best])
		i = best
	}
	return out
}

// lineWalkable — прямая между двумя точками нигде не пересекает непроходимую
// ячейку (проверка с шагом ~половина ячейки).
func (g *NavGrid) lineWalkable(a, b navPt) bool {
	dx := b.X - a.X
	dz := b.Z - a.Z
	dist := math.Sqrt(dx*dx + dz*dz)
	if dist < 1e-6 {
		return true
	}
	steps := int(dist / (g.step * 0.5))
	if steps < 1 {
		steps = 1
	}
	for s := 0; s <= steps; s++ {
		t := float64(s) / float64(steps)
		x := a.X + dx*t
		z := a.Z + dz*t
		ix, iz := g.cellOf(x, z)
		if !g.walk[iz*g.n+ix] {
			return false
		}
	}
	return true
}
