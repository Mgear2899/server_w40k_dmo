// W40K Eternal War — игровой сервер (заготовка multiplayer).
//
// Возможности:
//   - WebSocket /ws: чат, список игроков, пакетная трансляция позиций (AOI, 10 Гц).
//   - REST /api/players — список игроков в JSON.
//   - REST /api/health — проверка живости сервера.
//   - REST /api/register, /api/login — аккаунты (логин/пароль, bcrypt).
//   - REST /api/character — загрузка/создание/сохранение активного персонажа.
//   - REST /api/characters — список персонажей аккаунта и выбор активного.
//   - REST /api/talents — сохранение талантов персонажа (JSON в БД).
//   - REST /api/quests — определения квестов (таблица quest_definitions) +
//     прогресс персонажа (таблица player_quests).
//   - REST /api/items — определения предметов (item_template): хлам из
//     дропа мобов и экипировка.
//   - REST /api/mobs — типы монстров (таблица mobs): статы ИИ, награда,
//     внешний вид; точки спавна — таблица mob_spawns (перечитываются
//     каждые 30 секунд, новый монстр появляется у всех без рестарта).
//   - REST /api/settings — игровые настройки (таблица settings в БД).
//   - REST /api/events — история мировых ивентов (таблица events).
//
// Хранилище: PostgreSQL (флаг -db или DATABASE_URL) либо JSON-файл
// (флаг -data) как fallback без установленной БД.
//
// Ивенты: «Ритуал культистов» стартует по таймеру на особых площадках карты;
// успех усиливает Силы Хауса. Каждый ивент пишется в БД с временем начала
// (started_at) и завершения (finished_at) — см. events.go.
//
// Протокол (JSON, по одному сообщению на строку):
//
//	клиент -> сервер: {"type":"join","nick":"...","token":"..."}
//	                  {"type":"chat","text":"..."}
//	                  {"type":"state","state":{"x":0,"y":0,"z":0,"yaw":0,"hp":100,"max_hp":100,"class":"tactical","armor":"#3a4a6b","equipped":{"weapon":"chainsword","head":"iron_helm"},"aim":0}}
//	                  {"type":"enemy_hit","id":"e1","amount":10}
//	                  {"type":"pvp_hit","id":"p5","amount":25} — PvP между враждебными фракциями
//	                  {"type":"fx","fx":{"kind":"shoot",...}} — боевой эффект для соседей (AOI)
//	                  {"type":"leave"}
//	сервер -> клиент: {"type":"welcome","id":"..."}
//	                  {"type":"chat","nick":"...","text":"...","ts":...}
//	                  {"type":"player_joined","id":"...","nick":"..."}
//	                  {"type":"player_left","id":"...","nick":"..."}
//	                  {"type":"players","players":[{...}]}
//	                  {"type":"player_damaged","amount":..,"source":"e3"|"p5"}
//	                  {"type":"pvp_kill","nick":"...","amount":100} — убийство игрока врага
//	                  {"type":"event","event":{...}} — состояние ивента/баффа
//	раз в 100 мс (10 Гц) — пачкой и только то, что в AOI игрока (см. broadcastTick):
//	                  {"type":"players_state","players":[{"id":"p5","nick":"Bob","state":{...}}]}
//	                  {"type":"enemies","enemies":[{...}]} — список может быть пустым
//
// Запуск:  cd server && go run .
// Порт:    :8080 (меняется флагом -addr :9090)
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// protocolVersion — версия JSON-протокола WebSocket. Меняется при любом
// изменении формата сообщений (в т.ч. при добавлении type="loot").
const protocolVersion = "2"

func atan2f(y, x float64) float64 {
	return math.Atan2(y, x)
}

// PlayerState — позиция и состояние игрока в мире.
type PlayerState struct {
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Z       float64 `json:"z"`
	Yaw     float64 `json:"yaw"`
	HP      float64 `json:"hp"`
	MaxHP   float64 `json:"max_hp"`
	Class   string  `json:"class"`
	Armor   string  `json:"armor"`   // цвет брони (hex) из кастомизации
	Aim     float64 `json:"aim"`     // 0..1 — прицеливание (для позы оружия)
	Faction string  `json:"faction"` // фракция (sm|chaos) — сервер проставляет сам
	// Equipped — визуал экипировки соседям (слот -> id предмета): их аватары
	// рисуют те же скины, что и игрок (как в WoW). Чистая косметика —
	// на сервере не хранится, транслируется как есть (см. sanitizeEquipped).
	Equipped map[string]string `json:"equipped,omitempty"`
	// Weapon — силуэт активного классового оружия (задача «у классов по два
	// оружия, менять кнопками»): соседи рисуют ту же модель, что и владелец.
	// Косметика, транслируется как есть (см. sanitizeWeapon).
	Weapon string `json:"weapon,omitempty"`
	// WeaponSlot — активный слот оружия: 0 — в руке модель экипированного
	// предмета, 1 — классовое оружие второго слота. Косметика, но без неё
	// соседи не увидят переключения оружия на экипированную модель.
	WeaponSlot int `json:"weapon_slot,omitempty"`
	// Level — уровень персонажа (серверный, из БД): нужен мобам для агро
	// (aggroInterest). Клиент его не присылает и не получает (json:"-").
	Level int `json:"-"`
}

// sessionState — изменчивое состояние боя, которое сохраняется при выходе
// игрока: HP, мана, патроны двух слотов, состояние (жив/мёртв/дух) и точка,
// где лежит труп. Клиент шлёт его вместе с каждым state-пакетом (10 Гц),
// сервер нормализует и записывает в БД при отключении.
type sessionState struct {
	State      int       `json:"state"` // 0 NORMAL, 1 COVER, 2 DEAD, 3 GHOST
	HP         float64   `json:"hp"`
	Mana       float64   `json:"mana"`
	MaxMana    float64   `json:"max_mana"`
	WeaponSlot int       `json:"weapon_slot"`
	Ammo       [][]int   `json:"ammo"`   // [[магазин, запас], [магазин, запас]]
	Corpse     []float64 `json:"corpse"` // [x, y, z]
	Loc        string    `json:"loc"`    // main | forge
}

// normalizeSessionState — отфильтровать присланный клиентом JSON: только
// известные поля и разумные пределы. Иначе в БД попадёт что угодно.
func normalizeSessionState(raw []byte) (sessionState, bool) {
	var s sessionState
	if len(raw) == 0 || len(raw) > 8192 || json.Unmarshal(raw, &s) != nil {
		return sessionState{}, false
	}
	if s.State < 0 || s.State > 3 {
		s.State = 0
	}
	clampNum := func(v *float64, lo, hi float64) {
		if math.IsNaN(*v) {
			*v = lo
			return
		}
		if *v < lo {
			*v = lo
		} else if *v > hi {
			*v = hi
		}
	}
	clampNum(&s.HP, 0, 1e5)
	clampNum(&s.Mana, 0, 1e5)
	clampNum(&s.MaxMana, 0, 1e5)
	if s.WeaponSlot < 0 || s.WeaponSlot > 1 {
		s.WeaponSlot = 0
	}
	if len(s.Ammo) > 2 {
		s.Ammo = s.Ammo[:2]
	}
	for _, slot := range s.Ammo {
		for i, v := range slot {
			if v < 0 {
				slot[i] = 0
			} else if v > 1000000 {
				slot[i] = 1000000
			}
		}
	}
	if len(s.Corpse) > 3 {
		s.Corpse = s.Corpse[:3]
	}
	for _, v := range s.Corpse {
		if math.IsNaN(v) || math.Abs(v) > 1e4 {
			s.Corpse = nil
			break
		}
	}
	if s.Loc != "forge" {
		s.Loc = "main"
	}
	return s, true
}

// EnemyState — состояние врага для синхронизации с клиентами.
type EnemyState struct {
	ID      string  `json:"id"`
	Type    string  `json:"type"` // ID типа монстра (mobs.id) — клиент рисует по нему
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Z       float64 `json:"z"`
	Yaw     float64 `json:"yaw"`
	HP      float64 `json:"hp"`
	MaxHP   float64 `json:"max_hp"`
	State   string  `json:"state"`             // idle, chase, attack, dead
	Target  string  `json:"target"`            // ID цели (игрока или моба) для анимации
	Faction string  `json:"faction,omitempty"` // sm|chaos|tyranid — свой не трогаем
	// Anim — явное состояние анимации для клиента: idle|run|melee|fire|death.
	// Без него клиент не различает ближний и дальний бой по одному state=attack.
	Anim string `json:"anim,omitempty"`
}

// Enemy — враг на сервере (управление спавном, ИИ, здоровьем).
type Enemy struct {
	id        string
	mobID     string // тип монстра (mobs.id): статы ИИ читаются живьём из БД
	state     EnemyState
	brain     string // idle, chase, attack, dead
	target    *Client
	attackCd  float64
	homeX     float64 // точка спавна — «дом» для поводка (leash)
	homeZ     float64
	noRespawn bool   // страж ивента: не респавнится, убирается с карты
	spawned   bool   // false — dormancy редкой точки: моба нет на карте
	faction   string // фракция ивентового моба (sm|chaos); "" — обычный моб:
	// непустая фракция не агрится на игроков СВОЕЙ фракции (см. tick)
	corpseHideAt time.Time // когда труп исчезнет из рассылки (corpse_* из настроек)
	hasWander    bool      // есть ли текущая точка патруля (wander_radius)
	wanderX      float64   // точка патруля вокруг home (когда hasWander)
	wanderZ      float64
	wanderWait   float64 // пауза перед выбором новой точки патруля, сек
	// Форсированная агрессия: ID игрока, по которому выстрелили (моб гонит
	// именно его, даже если тот вне радиуса агро) и время памяти об обидчике.
	aggroID    string
	aggroUntil time.Time
	// Кэш пути навмеша (задача «NPC ходят по навмешу»): движение к цели идёт
	// по waypoints вместо прямой линии (обход препятствий). Пересчёт — когда
	// цель сдвинулась или путь исчерпан (pathCd — кулдаун между пересчётами).
	path      []navPt
	pathIdx   int
	pathGoalX float64
	pathGoalZ float64
	pathCd    float64
}

// EnemyManager — спавн, ИИ и синхронизация врагов.
type EnemyManager struct {
	mu      sync.RWMutex
	enemies map[string]*Enemy
	nextID  int
	hub     *Hub
	mobs    map[string]Mob // кэш типов (из hub.store, перечитывается каждые 30 сек)
	spawns  []MobSpawn     // кэш точек спавна
	// warnedMissing — уже предупреждали про этот mob_id (чтобы не спамить
	// в лог каждые 30 секунд, если в mob_spawns осталась ссылка на удалённый тип).
	warnedMissing map[string]bool
	nav           *NavGrid // сетка проходимости мира (навмеш, см. navmesh.go)
	navSig        uint64   // хэш набора препятствий (не пересобирать сетку зря)
	// onCultistDead — колбэк ивента при смерти стража-культиста
	// (вызывается асинхронно, эмитент мьютекс не держит).
	onCultistDead func(id string)
}

func newEnemyManager(hub *Hub) *EnemyManager {
	em := &EnemyManager{
		enemies:       make(map[string]*Enemy),
		hub:           hub,
		mobs:          make(map[string]Mob),
		warnedMissing: make(map[string]bool),
	}
	// Навмеш строится один раз при старте (рельеф + препятствия из БД).
	em.nav = newNavGrid(nil)
	return em
}

// fallbackMob — значения по умолчанию, если тип не нашёлся в БД
// (повторяют прежние захардкоженные статы).
func fallbackMob(id string) Mob {
	return Mob{
		ID: id, Name: "ТЕРМАГАУНТ", Rarity: "normal", Level: 3, HP: 61, XP: 33, KillTag: "tyranid",
		Model: "res://assets/models/dow2/armor/termagaunt_armour_common.gltf",
		Speed: 3.2, Aggro: 25, MeleeRange: 2.2, MeleeDamage: 15,
		RangedRange: 14, RangedDamage: 8, AttackCD: 1.6, RespawnSec: 25,
		Color: "#6a7a4a", EyeColor: "#aaff44", Scale: 1.0,
	}
}

// mobDef — тип монстра из кэша (или фолбэк, если его удалили из БД).
// Вызывается под мьютексом EnemyManager.
func (em *EnemyManager) mobDef(id string) Mob {
	if m, ok := em.mobs[id]; ok {
		return m
	}
	return fallbackMob(id)
}

// getMobDef — то же, но для внешних вызывателей, не держащих em.mu
// (ивенты читают имена/фразы мобов; кэш mobs пишется reloadDefs).
func (em *EnemyManager) getMobDef(id string) Mob {
	em.mu.RLock()
	defer em.mu.RUnlock()
	return em.mobDef(id)
}

// hasMobDef — существует ли тип монстра в кэше (шаблон из таблицы mobs).
// Нужно ГМ-командам: .npc add проверяет тип до записи точки в БД.
func (em *EnemyManager) hasMobDef(id string) bool {
	em.mu.RLock()
	defer em.mu.RUnlock()
	_, ok := em.mobs[id]
	return ok
}

// baseZone — полоса баз (|z| >= 150): враги-монстры туда не заходят
// (leash/wander/спавн — см. main.go), игроки спавнятся на z=±170.
// На PvP зона НЕ влияет: воевать можно везде, включая базы
// (решение «убрать защиту зоны совсем» — см. README, PvP).
// Базы на карте 600x500: площадки z∈[140,200] и z∈[-200,-140].
// Значение едино с навмешем (navBaseZone в navmesh.go закрывает те же клетки).
const baseZoneZ = navBaseZone

func baseZone(z float64) bool {
	return z <= -baseZoneZ || z >= baseZoneZ
}

// leash — «поводок» врага: дальше этого расстояния от точки спавна
// возвращается домой (мобов нельзя увести на базу).
const leash = 35.0

// aggroMemory — сколько секунд моб помнит, кто в него выстрелил, и гонит
// именно этого игрока (даже если тот вне радиуса агро).
const aggroMemory = 20 * time.Second

// loadDefs — прочитать типы монстров и точки спавна из БД (mobs/mob_spawns).
// Вызывается при старте и каждые 30 секунд (reloadDefs).
func (em *EnemyManager) loadDefs() error {
	mobs, err := em.hub.store.Mobs()
	if err != nil {
		return err
	}
	spawns, err := em.hub.store.MobSpawns()
	if err != nil {
		return err
	}
	em.mu.Lock()
	defer em.mu.Unlock()
	em.mobs = make(map[string]Mob, len(mobs))
	for _, m := range mobs {
		// Статы в БД — итоговые, без скалирования по уровню.
		em.mobs[m.ID] = m
	}
	em.spawns = spawns
	em.warnMissingMobSpawns(spawns)
	return nil
}

// buildNav — пересобрать навмеш из БД (рельеф + укрытия world_obstacles).
// Вызывается при старте (до spawnInitial) и из reloadDefs (под мьютексом).
// Мьютекс НЕ берётся внутри — на старте доступ эксклюзивный, в reloadDefs
// лок уже удержан; swap безопасен, т.к. tick/findPath читают под тем же локом.
func (em *EnemyManager) buildNav() {
	var obstacles []NavObstacle
	if em.hub != nil && em.hub.store != nil {
		obs, err := em.hub.store.Obstacles()
		if err != nil {
			log.Printf("навмеш: прочитать препятствия: %v", err)
		} else {
			obstacles = obs
		}
	}
	// Габариты деревьев/скал/техники/зданий из клиентского экспорта.
	if props, err := loadPropsObstacles(navWorldFile(navPropsObstaclesJSON)); err != nil {
		log.Printf("навмеш: пропы не прочитаны (%v) — только укрытия", err)
	} else {
		obstacles = append(obstacles, props...)
	}
	sig := navObstaclesSignature(obstacles)
	if em.nav != nil && em.navSig == sig {
		return // набор препятствий не изменился — не тратим секунды на пересчёт
	}
	em.nav = newNavGrid(obstacles)
	em.navSig = sig
}

// reloadDefs — перечитать БД и применить изменения без рестарта:
// новые точки заспавнить, удалённые убрать, у существующих обновить
// тип/позицию/статы. Логируется только при реальных изменениях.
func (em *EnemyManager) reloadDefs() {
	mobs, err := em.hub.store.Mobs()
	if err != nil {
		log.Printf("монстры: перечитать БД: %v", err)
		return
	}
	spawns, err := em.hub.store.MobSpawns()
	if err != nil {
		log.Printf("спавн: перечитать БД: %v", err)
		return
	}
	em.mu.Lock()
	defer em.mu.Unlock()

	// 1. Типы: заменить кэш (ИИ читает статы живьём, апдейт применится сам).
	em.mobs = make(map[string]Mob, len(mobs))
	for _, m := range mobs {
		// Статы в БД — итоговые, без скалирования по уровню.
		em.mobs[m.ID] = m
	}
	// HP-лимиты существующих мобов — под новый тип.
	for _, e := range em.enemies {
		def := em.mobDef(e.mobID)
		e.state.MaxHP = float64(def.HP)
		if e.state.HP > e.state.MaxHP {
			e.state.HP = e.state.MaxHP
		}
	}

	// 2. Точки: дифф (новые — заспавнить, пропавшие — убрать, изменённые — обновить).
	byID := make(map[string]MobSpawn, len(em.spawns))
	for _, sp := range em.spawns {
		byID[sp.ID] = sp
	}
	dbByID := make(map[string]MobSpawn, len(spawns))
	for _, sp := range spawns {
		dbByID[sp.ID] = sp
	}
	added, removed, changed := 0, 0, 0
	for id, sp := range dbByID {
		old, existed := byID[id]
		if !existed {
			em.spawnLocked(sp)
			added++
			continue
		}
		if old.MobID != sp.MobID || old.X != sp.X || old.Y != sp.Y || old.Z != sp.Z {
			if e, ok := em.enemies[id]; ok {
				e.mobID = sp.MobID
				e.state.Type = sp.MobID
				if f := em.mobDef(sp.MobID).Faction; f != "" {
					e.faction = f
					e.state.Faction = f
				}
				e.homeX, e.homeZ = sp.X, sp.Z
				if e.brain != "dead" {
					y := sp.Y
					if y == 0 {
						y = mobGroundY(sp.X, sp.Z)
					}
					e.state.X, e.state.Y, e.state.Z = sp.X, y, sp.Z
				}
			}
			changed++
		}
	}
	for id := range byID {
		if _, ok := dbByID[id]; !ok {
			delete(em.enemies, id) // мёртвому респавн-горутине проверка `ok` не даст оживить
			removed++
		}
	}
	em.spawns = spawns
	em.warnMissingMobSpawns(spawns)
	// Навмеш: пересобрать сетку (правки world_obstacles подхватываются).
	em.buildNav()
	if added+removed+changed > 0 {
		log.Printf("монстры: перезагрузка из БД — новых точек: %d, удалено: %d, изменено: %d, типов: %d",
			added, removed, changed, len(em.mobs))
	}
}

// spawnInitial — заспавнить врагов на точках из БД (mob_spawns).
func (em *EnemyManager) spawnInitial() {
	em.mu.Lock()
	defer em.mu.Unlock()
	for _, sp := range em.spawns {
		em.spawnLocked(sp)
	}
}

// spawnLocked — заспавнить точку из БД (вызывается под мьютексом).
func (em *EnemyManager) spawnLocked(sp MobSpawn) {
	def := em.mobDef(sp.MobID)
	y := sp.Y
	if y == 0 {
		y = mobGroundY(sp.X, sp.Z) // сид не задаёт Y — ставим на землю
	}
	e := &Enemy{
		id:    sp.ID,
		mobID: sp.MobID,
		state: EnemyState{
			ID: sp.ID, Type: sp.MobID, X: sp.X, Y: y, Z: sp.Z, Yaw: 0,
			HP: float64(def.HP), MaxHP: float64(def.HP), State: "idle", Target: "",
			Faction: def.Faction,
		},
		brain:   "idle",
		homeX:   sp.X,
		homeZ:   sp.Z,
		faction: def.Faction, // из БД: гвардия — sm, тираниды — tyranid и т.д.
	}
	em.enemies[sp.ID] = e
	em.armSpawn(e, sp)
}

// rollSpawn — шанс появления точки (mob_spawns.respawn_chance; <=0 или
// >=1 — всегда). Редкие моба (например, rare_beast) имеют шанс 0.15.
func (em *EnemyManager) rollSpawn(sp MobSpawn) bool {
	if sp.RespawnChance <= 0 || sp.RespawnChance >= 1 {
		return true
	}
	return rand.Float64() < sp.RespawnChance
}

// armSpawn — «оживить» точку с броском шанса: при неудаче моб уходит
// в dormancy (spawned=false — не виден клиентам, не действует) и пробует
// снова через respawn_sec своего типа. При успехе редкий моб объявляется
// в общем чате. Вызывается под мьютексом.
func (em *EnemyManager) armSpawn(e *Enemy, sp MobSpawn) {
	def := em.mobDef(e.mobID)
	if em.rollSpawn(sp) {
		e.spawned = true
		em.announceRare(e, def)
		return
	}
	e.spawned = false
	e.brain = "dead"
	e.state.State = "dead"
	log.Printf("спавн: %s (%s) не появился — шанс %.2f, повтор через %dс",
		sp.ID, sp.MobID, sp.RespawnChance, def.RespawnSec)
	go em.retrySpawnLater(e.id, def.RespawnSec)
}

// retrySpawnLater — dormancy: через respawn_sec повторить шанс появления
// точки. Если точку удалили из БД — точка исчезнет из кэша, и ветка
// `ok` не даст сделать что-либо.
func (em *EnemyManager) retrySpawnLater(id string, sec int) {
	d := time.Duration(sec) * time.Second
	if d < time.Second {
		d = time.Second
	}
	time.Sleep(d)
	em.mu.Lock()
	defer em.mu.Unlock()
	e, ok := em.enemies[id]
	if !ok || e.spawned {
		return
	}
	sp := em.spawnByID(id)
	if sp.ID == "" {
		return // точку удалили из БД — просто остаёмся спрятанными
	}
	def := em.mobDef(e.mobID)
	if em.rollSpawn(sp) {
		e.spawned = true
		e.brain = "idle"
		e.state.State = "idle"
		e.state.HP = e.state.MaxHP
		e.state.X, e.state.Z = e.homeX, e.homeZ
		e.state.Y = mobGroundY(e.homeX, e.homeZ)
		e.hasWander, e.wanderWait = false, 0 // новый круг патруля
		e.corpseHideAt = time.Time{}         // ожил — труп больше не прячем
		em.announceRare(e, def)
	} else {
		log.Printf("спавн: %s (%s) снова не появился — шанс %.2f, повтор через %dс",
			id, e.mobID, sp.RespawnChance, def.RespawnSec)
		go em.retrySpawnLater(id, def.RespawnSec)
	}
}

// spawnByID — точка спавна из кэша (пустой ID, если её удалили из БД).
// Вызывается под мьютексом EnemyManager.
func (em *EnemyManager) spawnByID(id string) MobSpawn {
	for _, sp := range em.spawns {
		if sp.ID == id {
			return sp
		}
	}
	return MobSpawn{}
}

// announceRare — объявить появление редкого/элитного моба в общем чате
// (анонимный СИСТЕМА-месседж). Рассылка асинхронная, чтобы не держать
// мьютекс EnemyManager на отправке.
func (em *EnemyManager) announceRare(e *Enemy, def Mob) {
	if def.Rarity == "" || def.Rarity == "normal" {
		return
	}
	log.Printf("монстры: редкий противник появился — %s (%s, rarity=%s)", def.Name, e.id, def.Rarity)
	go em.hub.broadcast(Message{
		Type: "chat", Nick: "СИСТЕМА",
		Text: fmt.Sprintf("Редкий противник: %s появился в мире!", def.Name),
	})
}

// spawnCultist — страж-культист ивента «Ритуал»: тип mobs["cultist"] из БД,
// стоит на площадке и не респавнится (убирается по завершении ивента).
// Фракция chaos: страж не агрится на игроков Хауса (они могут сорвать ритуал,
// убив стражей, но не провоцируют их) — см. EnemyManager.tick.
func (em *EnemyManager) spawnCultist(id string, x, z, yaw float64) {
	em.mu.Lock()
	defer em.mu.Unlock()
	def := em.mobDef("cultist")
	em.enemies[id] = &Enemy{
		id:    id,
		mobID: "cultist",
		state: EnemyState{
			ID: id, Type: "cultist", X: x, Y: mobGroundY(x, z), Z: z, Yaw: yaw,
			HP: float64(def.HP), MaxHP: float64(def.HP), State: "idle", Target: "",
			Faction: factionChaos,
		},
		brain:     "idle",
		homeX:     x,
		homeZ:     z,
		noRespawn: true,
		spawned:   true,
		faction:   factionChaos,
	}
}

// spawnWorldBoss — МИРОВОЙ БОСС (глобальный ивент): тип mobs["world_boss"] из
// БД, огромный и живучий; стоит на площадке event_sites (kind='boss') и не
// респавнится сам — убирается ивентом, как страж ритуала.
func (em *EnemyManager) spawnWorldBoss(id string, x, z float64) {
	em.mu.Lock()
	defer em.mu.Unlock()
	def := em.mobDef("world_boss")
	em.enemies[id] = &Enemy{
		id:    id,
		mobID: "world_boss",
		state: EnemyState{
			ID: id, Type: "world_boss", X: x, Y: mobGroundY(x, z), Z: z, Yaw: 0,
			HP: float64(def.HP), MaxHP: float64(def.HP), State: "idle", Target: "",
			Faction: factionChaos,
		},
		brain:     "idle",
		homeX:     x,
		homeZ:     z,
		noRespawn: true,
		spawned:   true,
		faction:   factionChaos, // босс Хауса: на игроков Хауса не агрится
	}
}

// bombingGuardMobID — тип стража площадки ивента «Огневая поддержка»
// (bombing, events.go). Это дружественный Спейс Маринам юнит, поэтому берём
// существующую строку mobs с faction=sm (imperial_infantry), а не удалённый
// imperial_guard: иначе клиент и сервер расходились бы по фракции/внешности.
const bombingGuardMobID = "imperial_infantry"

// spawnGuard — страж площадки ивента «Огневая поддержка» (bombing, events.go):
// тип mobs[bombingGuardMobID] из БД, фракция Спейс Маринов: стоит на площадке,
// вызывает огневую поддержку, не респавнится; не агрится на Марины (своя
// фракция), атакует Хаос. Убирается ивентом по завершении.
func (em *EnemyManager) spawnGuard(id string, x, z, yaw float64) {
	em.mu.Lock()
	defer em.mu.Unlock()
	def := em.mobDef(bombingGuardMobID)
	em.enemies[id] = &Enemy{
		id:    id,
		mobID: bombingGuardMobID,
		state: EnemyState{
			ID: id, Type: bombingGuardMobID, X: x, Y: mobGroundY(x, z), Z: z, Yaw: yaw,
			HP: float64(def.HP), MaxHP: float64(def.HP), State: "idle", Target: "",
			Faction: factionSM,
		},
		brain:     "idle",
		homeX:     x,
		homeZ:     z,
		noRespawn: true,
		spawned:   true,
		faction:   factionSM,
	}
}

// removeEnemy — убрать событийного врага с карты (конец ивента).
func (em *EnemyManager) removeEnemy(id string) {
	em.mu.Lock()
	defer em.mu.Unlock()
	delete(em.enemies, id)
}

// aliveCount — сколько врагов из списка ещё живы (прогресс ритуала).
func (em *EnemyManager) aliveCount(ids []string) int {
	em.mu.RLock()
	defer em.mu.RUnlock()
	n := 0
	for _, id := range ids {
		if e, ok := em.enemies[id]; ok && e.brain != "dead" {
			n++
		}
	}
	return n
}

// strike — удар ИИ по найденной цели: игроку уходит player_damaged,
// мобу — damageLocked (вызывается под мьютексом EnemyManager, без повторного
// захвата). Благодаря этому гвардия и тираниды воюют друг с другом на карте.
func (em *EnemyManager) strike(attackerID string, client *Client, mob *Enemy, amount float64) {
	if mob != nil {
		if em.hub != nil {
			// Моб бьёт моба — это не убийство игроком, лут не выдаём.
			em.damageLocked(mob, amount, attackerID, false)
		}
		return
	}
	if client != nil && em.hub != nil {
		em.hub.sendTo(client.id, Message{
			Type: "player_damaged", ID: client.id, Amount: amount, Source: attackerID,
		})
	}
}

// enemyFaction — фракция конкретного инстанса врага (по ID из пакета).
func (em *EnemyManager) enemyFaction(enemyID string) string {
	em.mu.RLock()
	defer em.mu.RUnlock()
	if e, ok := em.enemies[enemyID]; ok {
		return e.faction
	}
	return ""
}

// damage — нанести урон врагу (вызывается клиентом). attackerID — ID
// стрелка: по нему моб задирается на обидчика (см. aggroMemory).
func (em *EnemyManager) damage(id string, amount float64, attackerID string, credit bool) {
	em.mu.Lock()
	defer em.mu.Unlock()
	e, ok := em.enemies[id]
	if !ok || e.brain == "dead" {
		return
	}
	em.damageLocked(e, amount, attackerID, credit)
}

// damageLocked — урон уже найденному врагу под мьютексом EnemyManager
// (тот же путь смерти/трупа/респавна, что у damage; использует areaDamage).
func (em *EnemyManager) damageLocked(e *Enemy, amount float64, attackerID string, credit bool) {
	e.state.HP -= amount
	if e.state.HP <= 0 {
		// Лут персональный: его получает ТОЛЬКО тот, кто нанёс последний
		// урон с credit=true. Урон турели/ловушки или другого моба credit
		// не даёт — в этом случае лут не выпадает никому.
		killer := killerOf(attackerID, credit)
		lxy, lx, lz := e.state.Y, e.state.X, e.state.Z
		lmid, lid := e.mobID, e.id
		go func() {
			if em.hub != nil {
				em.hub.grantKillLoot(lid, lmid, killer, lx, lxy, lz)
			}
		}()
		e.brain = "dead"
		e.state.State = "dead"
		e.state.Anim = "death"
		e.state.HP = 0
		// Труп лежит по настройкам из БД (corpse_normal/corpse_rare/corpse_boss
		// по rarity монстра) и только потом исчезает из рассылки (см. snapshot).
		corpseFor := corpseSeconds(em.hub.store, em.mobDef(e.mobID).Rarity)
		e.corpseHideAt = time.Now().Add(time.Duration(corpseFor * float64(time.Second)))
		if e.noRespawn {
			// Страж ивента не респавнится; труп остаётся до конца ритуала,
			// ивент узнаёт о смерти через колбэк (без мьютекса EnemyManager).
			if em.onCultistDead != nil {
				id := e.id
				go em.onCultistDead(id)
			}
		} else {
			// Рестарт через respawn_sec монстра — на точке спавна. Но не раньше,
			// чем труп отлежит своё время (иначе труп «исчезнет» оживанием).
			respawnIn := time.Duration(em.mobDef(e.mobID).RespawnSec) * time.Second
			if d := time.Until(e.corpseHideAt); d > respawnIn {
				respawnIn = d
			}
			if respawnIn < time.Second {
				respawnIn = time.Second
			}
			go func(d time.Duration, id string) {
				time.Sleep(d)
				em.mu.Lock()
				defer em.mu.Unlock()
				if cur, ok := em.enemies[id]; ok && cur.brain == "dead" && !cur.noRespawn {
					sp := em.spawnByID(id)
					if !em.rollSpawn(sp) {
						// Шанс не выпал — dormancy до следующей попытки.
						cur.spawned = false
						go em.retrySpawnLater(id, em.mobDef(cur.mobID).RespawnSec)
						return
					}
					cur.spawned = true
					cur.brain = "idle"
					cur.state.State = "idle"
					cur.state.HP = cur.state.MaxHP
					cur.state.Target = ""
					cur.state.X = cur.homeX // возвращаем к точке спавна
					cur.state.Z = cur.homeZ
					cur.state.Y = mobGroundY(cur.homeX, cur.homeZ)
					cur.hasWander, cur.wanderWait = false, 0 // новый круг патруля
					cur.corpseHideAt = time.Time{}           // ожил — труп больше не прячем
					em.announceRare(cur, em.mobDef(cur.mobID))
				}
			}(respawnIn, e.id)
		}
	} else if e.brain == "idle" {
		// Рассердился — начинает преследовать.
		e.brain = "chase"
		e.state.State = "chase"
	}
	// Задело стрелка — моб задирается на него и бежит к нему, даже если
	// тот стоит дальше радиуса агро (обычный поиск цели по радиусу его бы
	// не увидел). Память об обидчике — aggroMemory секунд.
	if attackerID != "" && em.canAggro(e, attackerID) {
		e.aggroID = attackerID
		e.aggroUntil = time.Now().Add(aggroMemory)
		if e.brain == "idle" {
			e.brain = "chase"
			e.state.State = "chase"
		}
	}
}

// canAggro — может ли моб злиться на этого игрока: игрок живой, на большой
// карте, не на базе и не своей фракции (ивентовые стражи не переходят на
// своих — см. tick).
func (em *EnemyManager) canAggro(e *Enemy, playerID string) bool {
	cl := em.hub.clientByID(playerID)
	if cl == nil || cl.getLoc() != "main" {
		return false
	}
	st, ok := cl.state()
	if !ok || st.HP <= 0 {
		return false
	}
	if baseZone(st.Z) {
		return false // на базах фракций игроки не атакуются
	}
	if e.faction != "" && st.Faction == e.faction {
		return false // своя фракция
	}
	return true
}

// areaDamage — урон по площади (ковровая бомбардировка, events.go): бьёт
// обычных мобов и стражей Хауса; стражей площадки SM (faction="sm") своя
// поддержка не трогает. Погибшие идут по общим правилам (труп, респавн,
// колбэк смерти стража). Возвращает число задетых.
func (em *EnemyManager) areaDamage(x, z, radius, amount float64) int {
	em.mu.Lock()
	defer em.mu.Unlock()
	r2 := radius * radius
	n := 0
	for _, e := range em.enemies {
		if e.brain == "dead" || !e.spawned {
			continue
		}
		if e.faction == factionSM {
			continue
		}
		dx, dz := e.state.X-x, e.state.Z-z
		if dx*dx+dz*dz > r2 {
			continue
		}
		// Ковровая бомбардировка — не убийство игроком, лута нет.
		em.damageLocked(e, amount, "", false)
		n++
	}
	return n
}

// aggroInterest — «интерес» моба к игроку по его уровню (задание «агро зависит
// от уровня»): уровень 1 — 100% радиуса агро, дальше −4% за уровень, пол 20%
// (уровневый игрок почти не агрит обычных мобов, но не становится неуязвимым).
func aggroInterest(level int) float64 {
	if level <= 1 {
		return 1.0
	}
	m := 1.0 - 0.04*float64(level-1)
	if m < 0.2 {
		m = 0.2
	}
	return m
}

// moveStraight — движение по прямой к цели (фолбэк, когда нет пути навмеша
// или навмеш не построен). Поворот к цели; не заходит в полосу баз, если
// allowBase=false.
func (em *EnemyManager) moveStraight(e *Enemy, gx, gz, speed float64, allowBase bool) {
	dx := gx - e.state.X
	dz := gz - e.state.Z
	d := math.Sqrt(dx*dx + dz*dz)
	if d < 1e-6 {
		return
	}
	inv := 1.0 / d
	nx := e.state.X + dx*inv*speed
	nz := e.state.Z + dz*inv*speed
	if !allowBase && baseZone(nz) {
		return
	}
	e.state.Yaw = atan2f(-dx, -dz)
	e.state.X = nx
	e.state.Z = nz
	e.state.Y = mobGroundY(nx, nz) // держим модель на рельефе
}

// moveToward — движение к цели (gx, gz) через навмеш: путь A* кэшируется и
// пересчитывается, когда цель сдвинулась > 4 м или путь исчерпан (не чаще
// раза в 0.4 с). Враг идёт по waypoints (обходя препятствия/скалы/воду); если
// пути нет (остров/обрыв) — идёт напрямую. Вызывается под мьютексом.
func (em *EnemyManager) moveToward(e *Enemy, gx, gz, speed float64, allowBase bool) {
	if em.nav == nil {
		em.moveStraight(e, gx, gz, speed, allowBase)
		return
	}
	// Нужен ли пересчёт пути: нет пути, цель ушла > 4 м от кэша, путь кончился.
	dgx := gx - e.pathGoalX
	dgz := gz - e.pathGoalZ
	need := len(e.path) == 0 || e.pathIdx >= len(e.path) || dgx*dgx+dgz*dgz > 16.0
	if need && e.pathCd <= 0 {
		if path, ok := em.nav.findPath(e.state.X, e.state.Z, gx, gz); ok && len(path) > 0 {
			e.path = path
			e.pathIdx = 0
			e.pathGoalX, e.pathGoalZ = gx, gz
		} else {
			e.path = nil // пути нет — напрямую (фолбэк)
		}
		e.pathCd = 0.4
	}
	if e.pathCd > 0 {
		e.pathCd -= 0.1
	}
	if len(e.path) == 0 {
		em.moveStraight(e, gx, gz, speed, allowBase)
		return
	}
	// Дошли до конца пути — подойти к цели напрямую и сбросить кэш.
	if e.pathIdx >= len(e.path) {
		em.moveStraight(e, gx, gz, speed, allowBase)
		e.path = nil
		return
	}
	// Идём к текущей точке пути.
	wp := e.path[e.pathIdx]
	dx := wp.X - e.state.X
	dz := wp.Z - e.state.Z
	if dx*dx+dz*dz < 0.7*0.7 {
		e.pathIdx++ // достигли точки — возьмём следующую на следующем тике
		return
	}
	d := math.Sqrt(dx*dx + dz*dz)
	inv := 1.0 / d
	nx := e.state.X + dx*inv*speed
	nz := e.state.Z + dz*inv*speed
	if !allowBase && baseZone(nz) {
		return
	}
	e.state.Yaw = atan2f(-dx, -dz)
	e.state.X = nx
	e.state.Z = nz
	e.state.Y = mobGroundY(nx, nz)
}

// tick — один шаг ИИ врагов (вызывается каждые 100 мс).
func (em *EnemyManager) tick() {
	em.mu.Lock()
	defer em.mu.Unlock()

	players := em.hub.snapshot()
	for _, e := range em.enemies {
		if e.brain == "dead" {
			continue
		}
		// Статы типа монстра из БД (живые: правки подхватываются перезагрузкой).
		def := em.mobDef(e.mobID)
		// Поводок: враг дальше leash от точки спавна — идёт домой.
		homeDx := e.homeX - e.state.X
		homeDz := e.homeZ - e.state.Z
		homeDistSq := homeDx*homeDx + homeDz*homeDz
		if homeDistSq > leash*leash {
			e.target = nil
			e.state.Target = ""
			e.aggroID = "" // обидчика отпустили — моб успокоился и пошёл домой
			e.brain = "chase"
			e.state.State = "chase"
			e.state.Anim = "run"
			// Идём домой через навмеш (вокруг препятствий), а не напрямую.
			em.moveToward(e, e.homeX, e.homeZ, def.Speed*0.1, false)
			continue
		}
		// Форсированная агрессия: по мобу выстрелили — он гонит именно
		// стрелка, даже если тот стоит дальше радиуса агро (обычный поиск
		// цели по радиусу его бы не увидел).
		var forced *Client
		var forcedX, forcedZ float64
		if e.aggroID != "" {
			if time.Now().After(e.aggroUntil) {
				e.aggroID = "" // память об обидчике истекла
			} else if em.canAggro(e, e.aggroID) {
				if cl := em.hub.clientByID(e.aggroID); cl != nil {
					forced = cl
					if st, ok := cl.state(); ok {
						forcedX, forcedZ = st.X, st.Z
					}
				}
			}
		}
		// Найти ближайшего живого игрока, интересного мобу (квадраты расстояний):
		//   - уровень игрока выше → интерес ниже (aggroInterest, задание «агро от
		//     уровня»: чем выше уровень, тем меньше к нему интерес);
		//   - ивентовые мобы (faction) не агрятся на игроков СВОЕЙ фракции —
		//     хаус может стрелять по стражам хауса, не провоцируя их.
		var nearest *Client
		var mobTarget *Enemy // цель-моб (гвардия ↔ тираниды/хаос)
		var nearestX, nearestZ float64
		nearestDistSq := -1.0 // «нет цели», пока никто не подошёл
		for _, p := range players {
			if p.State.HP <= 0 {
				continue
			}
			// Игроки второй карты живут в локальных координатах: их точки
			// (0..±78) пересекаются с центром main, поэтому в ИИ не берём.
			cl := em.hub.clientByID(p.ID)
			if cl == nil || cl.getLoc() != "main" {
				continue
			}
			if baseZone(p.State.Z) {
				continue // на базах фракций игроки не атакуются
			}
			if e.faction != "" && p.State.Faction == e.faction {
				continue // своя фракция — моб на неё не переходит
			}
			r := def.Aggro * aggroInterest(p.State.Level)
			dx := p.State.X - e.state.X
			dz := p.State.Z - e.state.Z
			distSq := dx*dx + dz*dz
			if distSq < r*r && (nearestDistSq < 0 || distSq < nearestDistSq) {
				nearestDistSq = distSq
				nearest = cl
				nearestX, nearestZ = p.State.X, p.State.Z
			}
		}
		if forced != nil {
			// Обидчик приоритетнее: моб бежит к тому, по кому стреляли.
			nearest = forced
			nearestX, nearestZ = forcedX, forcedZ
			nearestDistSq = (forcedX-e.state.X)*(forcedX-e.state.X) +
				(forcedZ-e.state.Z)*(forcedZ-e.state.Z)
		} else if e.faction != "" {
			// Моб против моба: гвардия (sm) охотится на тиранидов и хаос,
			// тираниды/хаос — друг на друга и на гвардию. Своя фракция — не цель.
			var foe *Enemy
			foeDistSq := -1.0
			for _, other := range em.enemies {
				if other == e || !other.spawned || other.brain == "dead" ||
					other.faction == "" || other.faction == e.faction {
					continue
				}
				dx := other.state.X - e.state.X
				dz := other.state.Z - e.state.Z
				d2 := dx*dx + dz*dz
				if d2 > def.Aggro*def.Aggro {
					continue
				}
				if foeDistSq < 0 || d2 < foeDistSq {
					foeDistSq, foe = d2, other
				}
			}
			if foe != nil && (nearest == nil || foeDistSq < nearestDistSq) {
				nearest = nil // цель — моб, не игрок
				nearestX, nearestZ = foe.state.X, foe.state.Z
				nearestDistSq = foeDistSq
				mobTarget = foe
			}
		}
		if nearest == nil && mobTarget == nil {
			e.brain = "idle"
			e.state.State = "idle"
			e.state.Anim = "idle"
			e.state.Target = ""
			em.wanderStep(e, def) // патруль территории (wander_radius из БД)
			continue
		}
		e.target = nearest
		if mobTarget != nil {
			e.state.Target = mobTarget.id
		} else {
			e.state.Target = nearest.id
		}
		dx := nearestX - e.state.X
		dz := nearestZ - e.state.Z
		dist := nearestDistSq
		// Поворот к цели.
		e.state.Yaw = atan2f(-dx, -dz)
		if dist <= def.MeleeRange*def.MeleeRange {
			e.brain = "attack"
			e.state.State = "attack"
			e.state.Anim = "melee"
			e.attackCd -= 0.1
			if e.attackCd <= 0 {
				e.attackCd = def.AttackCD
				em.strike(e.id, nearest, mobTarget, def.MeleeDamage)
			}
		} else if def.RangedRange > 0 && dist <= def.RangedRange*def.RangedRange {
			e.brain = "attack"
			e.state.State = "attack"
			e.state.Anim = "fire"
			e.attackCd -= 0.1
			if e.attackCd <= 0 {
				e.attackCd = def.AttackCD
				em.strike(e.id, nearest, mobTarget, def.RangedDamage)
			}
		} else {
			e.brain = "chase"
			e.state.State = "chase"
			e.state.Anim = "run"
			// Движение к цели через навмеш (обход препятствий); не заходим
			// на полосу баз, даже если цель бежит вдоль неё.
			em.moveToward(e, nearestX, nearestZ, def.Speed*0.1, false)
		}
	}
}

// wanderStep — «патруль» монстра без цели: ходит вокруг точки спавна в
// радиусе mobs.wander_radius (как рарники в WoW — редкий зверь не стоит
// столбом). Работает для spawned-врагов; точки патруля — вне полосы баз.
// Вызывается под мьютексом EnemyManager.
func (em *EnemyManager) wanderStep(e *Enemy, def Mob) {
	if def.WanderRadius <= 0 {
		return // моб без патруля — стоит на точке (как прежде)
	}
	if e.wanderWait > 0 {
		e.wanderWait -= 0.1
		return
	}
	if e.hasWander {
		// Двигаемся к текущей точке патруля через навмеш (вокруг препятствий).
		dx := e.wanderX - e.state.X
		dz := e.wanderZ - e.state.Z
		distSq := dx*dx + dz*dz
		if distSq < 0.6*0.6 {
			e.hasWander = false
			e.wanderWait = 2.0 + rand.Float64()*4.0 // постоять у точки
			return
		}
		em.moveToward(e, e.wanderX, e.wanderZ, def.Speed*0.1, false)
		return
	}
	// Выбрать новую точку патруля рядом с «домом».
	x, z, ok := rollWander(e.homeX, e.homeZ, def.WanderRadius)
	if !ok {
		return // все броски попали в полосу баз — стоим
	}
	e.wanderX, e.wanderZ = x, z
	e.hasWander = true
}

// rollWander — случайная точка патруля вокруг «дома» в радиусе radius
// (минимум 3 м от центра, чтобы моб не кружился на месте); точки в полосе
// баз (baseZone) отклоняются до 8 бросков.
func rollWander(homeX, homeZ, radius float64) (float64, float64, bool) {
	if radius < 1 {
		return 0, 0, false
	}
	minDist := math.Min(3.0, radius)
	for i := 0; i < 8; i++ {
		ang := rand.Float64() * 2 * math.Pi
		dist := minDist + rand.Float64()*(radius-minDist)
		x := homeX + math.Cos(ang)*dist
		z := homeZ + math.Sin(ang)*dist
		if !baseZone(z) {
			return x, z, true
		}
	}
	return 0, 0, false
}

// snapshot — копия состояния врагов (для рассылки клиентам).
// Dormancy-враги редких точек (spawned=false) не попадают в снимок:
// клиентам они не видны, пока шанс спавна не выпадет.
// Трупы: мёртвый моб уходит из рассылки, когда отлежал настройку corpse_*
// (normal/rare/elite) — клиент видит исчезновение трупа и удаляет узел.
func (em *EnemyManager) snapshot() []EnemyState {
	em.mu.RLock()
	defer em.mu.RUnlock()
	now := time.Now()
	out := make([]EnemyState, 0, len(em.enemies))
	for _, e := range em.enemies {
		if !e.spawned {
			continue
		}
		if e.brain == "dead" && !e.corpseHideAt.IsZero() && now.After(e.corpseHideAt) {
			continue // труп отлежал своё время — из рассылки убран
		}
		out = append(out, e.state)
	}
	return out
}

// broadcastEnemies — AOI-рассылка врагов: каждому клиенту свой список врагов
// в радиусе aoiRadius от его позиции (снимок врагов берётся один раз на тик).
// Список может быть пустым (врагов рядом нет) — клиент очищает мобов
// по пустому списку.
func (em *EnemyManager) broadcastEnemies(snaps []playerSnap) {
	enemies := em.snapshot()
	r2 := aoiRadius * aoiRadius
	for i := range snaps {
		s := &snaps[i]
		near := make([]EnemyState, 0, 8)
		// Мобы и их координаты принадлежат большой карте. В Кузне врагов
		// сервера пока нет; пустой список очищает возможные старые узлы.
		if s.loc == "main" {
			for _, e := range enemies {
				dx := e.X - s.st.X
				dz := e.Z - s.st.Z
				if dx*dx+dz*dz <= r2 {
					near = append(near, e)
				}
			}
		}
		trySend(s.c, Message{Type: "enemies", Enemies: near})
	}
}

// PlayerInfo — публичная информация об игроке для списка.
type PlayerInfo struct {
	ID    string `json:"id"`
	Nick  string `json:"nick"`
	State PlayerState
	// Loc — карта игрока. Нужна клиенту, чтобы отбросить снапшот, пришедший
	// в полёте со старой карты сразу после смены локации.
	Loc string `json:"loc,omitempty"`
}

// aoiPlayer — элемент списка players_state: формат id/nick/state (в отличие
// от PlayerInfo, где State уходит в список players при входе/выходе с
// заглавной буквы — формат players не меняем).
type aoiPlayer struct {
	ID    string      `json:"id"`
	Nick  string      `json:"nick"`
	State PlayerState `json:"state"`
	Loc   string      `json:"loc,omitempty"`
}

// Message — общий конверт протокола.
type Message struct {
	Type string `json:"type"`
	// Protocol — версия протокола: клиент обязан явно ругаться при несовпадении.
	Protocol string       `json:"protocol,omitempty"`
	ID       string       `json:"id,omitempty"`
	Nick     string       `json:"nick,omitempty"`
	Token    string       `json:"token,omitempty"` // токен авторизации (join)
	Text     string       `json:"text,omitempty"`
	TS       int64        `json:"ts,omitempty"`
	State    *PlayerState `json:"state,omitempty"`
	// Session — изменчивое состояние боя (HP/мана/патроны/труп), сохранение
	// которого при выходе требуется для восстановления персонажа.
	Session json.RawMessage `json:"session,omitempty"`
	Players []PlayerInfo    `json:"players,omitempty"`
	Enemies []EnemyState    `json:"enemies,omitempty"`
	// Loot — предметы, выпавшие игроку с убитого моба (type="loot").
	Loot []DroppedItem `json:"loot,omitempty"`
	// NoCredit — урон от турели/ловушки: не считается убийством игроком.
	NoCredit bool          `json:"no_credit,omitempty"`
	Amount   float64       `json:"amount,omitempty"`
	Source   string        `json:"source,omitempty"`  // ID существа-источника (облачко реплики)
	Yell     bool          `json:"yell,omitempty"`    // КРИК НА ВСЮ КАРТУ: строка красным в чате
	Loc      string        `json:"loc,omitempty"`     // локация мира (join: куда зашёл клиент)
	Event    *EventState   `json:"event,omitempty"`   // состояние ивента мира (type=event)
	Capture  *CaptureState `json:"capture,omitempty"` // точка захвата (type=capture)
	World    *WorldState   `json:"world,omitempty"`   // время суток и погода (type=world)
	Fx       *FxEvent      `json:"fx,omitempty"`      // боевой эффект (type=fx)
	// Pos — позиция отправителя [x, z] для сообщения chat (облачко реплики
	// у всех, даже если аватара говорящего ещё нет/нет в AOI). Массив, а не
	// отдельные x/z: на спавне x=0 и omitempty скрывал бы координату;
	// nil у прочих типов сообщений.
	Pos []float64 `json:"pos,omitempty"`
	// Faction — фракция отправителя (capture_point: кто хочет захватить).
	Faction string `json:"faction,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Error   string `json:"error,omitempty"`
	Data    string `json:"data,omitempty"`
}

// FxEvent — боевой эффект игрока для других клиентов (трассер, удар ближнего
// боя, полёт гранаты, вспышка способности). Клиенты рисуют его локально на
// аватаре отправителя (задача «эффекты для смотрящих на игрока»). Координаты
// — мировые; X/Y/Z — точка выстрела/позиция игрока, EX/EY/EZ — конец
// трассера (shoot) или скорость полёта гранаты (grenade). Yaw — поворот
// персонажа (для дуги melee). Data — доп. данные (id класса для ability).
type FxEvent struct {
	Kind string  `json:"kind"` // shoot | melee | grenade | ability | explosion
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
	EX   float64 `json:"ex,omitempty"`
	EY   float64 `json:"ey,omitempty"`
	EZ   float64 `json:"ez,omitempty"`
	Yaw  float64 `json:"yaw"`
	Data string  `json:"data,omitempty"`
}

// MarshalJSON — сериализация сообщения. AOI-пакеты players_state и enemies
// собираются отдельно: их поле players/enemies обязано присутствовать всегда,
// даже когда список пуст (свойство omitempty удалило бы его, а пустой список —
// это сигнал клиенту «рядом никого/ничего»).
func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message // копия без нашего метода — иначе рекурсия
	switch m.Type {
	case "players_state":
		players := make([]aoiPlayer, len(m.Players))
		for i, p := range m.Players {
			players[i] = aoiPlayer{ID: p.ID, Nick: p.Nick, State: p.State, Loc: p.Loc}
		}
		return json.Marshal(struct {
			Type    string      `json:"type"`
			Players []aoiPlayer `json:"players"`
		}{Type: m.Type, Players: players})
	case "enemies":
		if m.Enemies == nil {
			m.Enemies = []EnemyState{}
		}
		return json.Marshal(struct {
			Type    string       `json:"type"`
			Enemies []EnemyState `json:"enemies"`
		}{Type: m.Type, Enemies: m.Enemies})
	default:
		return json.Marshal(plain(m))
	}
}

// Client — одно WebSocket-соединение.
type Client struct {
	id           string
	nick         string
	accountID    int64 // аккаунт из токена (0 = аноним, позиция не сохраняется)
	hub          *Hub
	conn         *websocket.Conn
	send         chan Message
	mu           sync.Mutex // защищает st/stSeen/faction/loc/role/pvpAt (пишется читающей горутиной)
	st           PlayerState
	stSeen       bool   // получено ли хотя бы одно state-сообщение
	faction      string // фракция персонажа: "sm" | "chaos" (для ивентов и PvP)
	loc          string // локация мира: "main" (большая карта) | "forge" (Кузня «Горн»)
	role         int    // роль аккаунта: 1 = игрок, 2 = ГМ (задача «роли»)
	pvpAt        string // кто последним нанёс PvP-урон (для награды за убийство)
	pvpHitAt     time.Time
	pvpLogAt     time.Time
	fxWindow     time.Time
	fxCount      int
	session      sessionState // последнее состояние боя — пишется в БД на выходе
	hasSession   bool
	charFaction  string
	charClass    string
	charArmor    string
	charEquipped map[string]string
}

// getFaction — фракция персонажа (потокобезопасно; "" — не залогинен/аноним).
func (c *Client) getFaction() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.faction
}

// getLoc — локация мира клиента (потокобезопасно). Клиент шлёт её в join;
// до join — "main" (дефолт пустой строки приводится к нему при чтении).
// Зачем: main и forge — разные системы координат. По loc фильтруются AOI,
// мобы/ИИ, PvP, события, fx и сохранение позиции, чтобы игроки двух карт
// не видели и не задевали друг друга.
func (c *Client) getLoc() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loc == "" {
		return "main"
	}
	return c.loc
}

// inForest — находится ли клиент на второй (хвойной) земле. Погода и мировые
// баффы этой зоны не касаются: сервер не шлёт туда погоду/бафф, а клиент
// дополнительно гасит визуальные эффекты.
// Граница: X >= 300 (Z в пределах новой карты).
func (c *Client) inForest() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stSeen && c.st.X >= navForestStartX
}

// getRole — роль аккаунта клиента (потокобезопасно): 1 = игрок, 2 = ГМ.
// Нужна для ГМ-команд (создание NPC/мобов на карте, запись в БД).
func (c *Client) getRole() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role == 0 {
		return 1
	}
	return c.role
}

// isGM — имеет ли клиент права ГМ (роль 2).
func (c *Client) isGM() bool {
	return c.getRole() >= 2
}

// state — копия текущего состояния (потокобезопасно).
func (c *Client) state() (PlayerState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st, c.stSeen
}

// stateAndLoc — позиция и локация одним захватом. Нужен при сохранении
// позиции на выходе: переключение main↔forge не должно разъехаться между
// двумя отдельными чтениями.
func (c *Client) stateAndLoc() (PlayerState, bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	loc := c.loc
	if loc == "" {
		loc = "main"
	}
	return c.st, c.stSeen, loc
}

// Пороги отсечки неизменившегося входящего state (см. setState):
// стоящий на месте игрок шлёт state 10 раз/с без изменений.
const (
	minStateMove = 0.05 // сдвиг позиции, чтобы state считался новым
	minStateYaw  = 0.01 // поворот, чтобы state считался новым
)

// setState — записать состояние игрока (потокобезопасно).
// Рассылки здесь нет: трансляция идёт пачкой раз в 100 мс (broadcastTick).
// Совсем неизменившийся state (сдвиги меньше minStateMove, поворот меньше
// minStateYaw) отбрасывается — экономим входящий поток.
// Фракцию проставляет сервер из персонажа (клиент её не передаёт — иначе
// можно было бы подделать PvP-нейтральность).
// Переход hp с >0 на <=0 — смерть: если жертву недавно били в PvP
// (см. Hub.pvpHit), награда за убийство уходит последнему атакующему.
func (c *Client) setState(st PlayerState) {
	c.mu.Lock()
	st.Faction = c.faction
	st.Class = c.charClass
	st.Armor = c.charArmor
	st.Equipped = c.charEquipped
	st.Weapon = sanitizeWeapon(st.Weapon)
	st.WeaponSlot = clampSlot(st.WeaponSlot)
	st.Level = c.st.Level
	prev := c.st
	had := c.stSeen
	var killer, victimNick string
	if had && !stateChanged(prev, st) {
		c.mu.Unlock()
		return
	}
	if had && prev.HP > 0 && st.HP <= 0 && c.pvpAt != "" &&
		time.Since(c.pvpHitAt) < pvpCreditWindow {
		killer = c.pvpAt
		victimNick = c.nick
	}
	c.st = st
	c.stSeen = true
	c.mu.Unlock()
	if killer != "" {
		c.hub.sendTo(killer, Message{
			Type: "pvp_kill", ID: c.id, Nick: victimNick, Amount: pvpKillXP,
		})
	}
}

// stateChanged — отличается ли st от prev настолько, чтобы её принимать.
// Позиция и поворот — главный признак; hp/прицел/класс/броню/визуал
// экипировки пропускаем всегда, иначе стоящий на месте игрок не получил бы
// синхронизацию урона или смены предметов.
func stateChanged(prev, st PlayerState) bool {
	dx, dy, dz := st.X-prev.X, st.Y-prev.Y, st.Z-prev.Z
	if dx*dx+dy*dy+dz*dz >= minStateMove*minStateMove {
		return true
	}
	if math.Abs(st.Yaw-prev.Yaw) >= minStateYaw {
		return true
	}
	return st.HP != prev.HP || st.MaxHP != prev.MaxHP ||
		st.Aim != prev.Aim || st.Class != prev.Class ||
		st.Armor != prev.Armor || st.Weapon != prev.Weapon ||
		st.WeaponSlot != prev.WeaponSlot ||
		!maps.Equal(st.Equipped, prev.Equipped)
}

// clampSlot — активный слот оружия только 0/1 (защита от мусора в снапшоте).
func clampSlot(in int) int {
	if in == 1 {
		return 1
	}
	return 0
}

// sanitizeWeapon — отсечка силуэта активного оружия из state-сообщения:
// только известные клиентские силуэты (см. Appearance.WEAPON_LOOK_BY_ITEM и
// WEAPON_LOOK_BY_CLASS в Scripts/appearance.gd). Косметика: на геймплей не
// влияет, но не даём флудить мусором.
func sanitizeWeapon(in string) string {
	switch in {
	case "bolter", "chainsword", "heavy_bolter", "narthecium", "pistol", "staff",
		"sniper", "flamer", "plasma", "shotgun", "autogun":
		return in
	}
	return ""
}

// sanitizeEquipped — отсечка визуала экипировки из state-сообщения: только
// канонические слоты аватара (см. Scripts/inventory.gd EQUIP_SLOTS) и короткие
// id предметов; старые слоты сохраняются для совместимости сейвов.
// Косметика: на геймплей не влияет, но не даём флудить мусором.
func sanitizeEquipped(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for _, slot := range []string{
		"armor", "shoulders", "head", "backpack",
		"left_hand", "right_hand", "accessory_1", "accessory_2",
		"arms", "legs", "belt", "trophy",
		"weapon", "chest", "feet",
	} {
		if id, ok := in[slot]; ok && id != "" && len(id) <= 32 {
			out[slot] = id
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Hub — центральный хуб: все клиенты и их состояние.
type Hub struct {
	mu      sync.RWMutex
	clients map[string]*Client
	nextID  int
	enemies *EnemyManager
	events  *EventManager   // мировые ивенты («Ритуал культистов»)
	capture *CaptureManager // точка захвата в центре карты (общая для всех)
	world   *WorldManager   // время суток и погода (метель)
	store   Storage         // хранилище (сохранение координат при выходе игрока)
	sess    *sessions       // токены -> accountID (привязка WS-сессии к аккаунту)
}

// savePositionOn — сохранить позицию клиента в хранилище (если аккаунт известен).
func (h *Hub) savePositionOn(c *Client) {
	if h.store == nil || c.accountID == 0 {
		return
	}
	// Локацию и позицию читаем одним захватом: иначе переход main→forge между
	// двумя чтениями позволил бы записать локальные координаты Кузни как
	// позицию большой карты (персонаж оказался бы внутри горы).
	st, seen, loc := c.stateAndLoc()
	if loc != "main" {
		return
	}
	if !seen {
		return // игрок ещё не входил в мир — позиция неизвестна
	}
	// Позиция вне 600×500 — битая (NaN уже отфильтрован клиентом); не
	// сохраняем, чтобы персонаж не появился за пределами карты.
	if st.X < navWorldMinX-1 || st.X > navWorldMaxX+1 ||
		math.Abs(st.Z) > navWorldMaxZ+1 {
		return
	}
	if err := h.store.SavePosition(c.accountID, st.X, st.Y, st.Z, st.Yaw); err != nil {
		log.Printf("save position %s (#%d): %v", c.nick, c.accountID, err)
	}
}

// saveSessionOn — сохранить состояние боя (HP/мана/патроны/смерть/труп)
// в БД при выходе игрока. В отличие от позиции, не зависит от локации:
// и Кузня, и большая карта хранят координаты трупа в одном JSON (поле loc
// позволяет клиенту не подменить чужой труп при входе в другую карту).
func (h *Hub) saveSessionOn(c *Client) {
	if h.store == nil || c.accountID == 0 {
		return
	}
	c.mu.Lock()
	if !c.hasSession {
		c.mu.Unlock()
		return
	}
	state, err := json.Marshal(c.session)
	c.mu.Unlock()
	if err != nil {
		return
	}
	if err := h.store.SaveSessionState(c.accountID, string(state)); err != nil {
		log.Printf("save session %s (#%d): %v", c.nick, c.accountID, err)
	}
}

func newHub() *Hub {
	h := &Hub{clients: make(map[string]*Client)}
	h.enemies = newEnemyManager(h)
	return h
}

// register добавляет клиента и возвращает его ID.
func (h *Hub) register(c *Client) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	c.id = sprintfID(h.nextID)
	h.clients[c.id] = c
	return c.id
}

func sprintfID(n int) string {
	return fmt.Sprintf("p%d", n)
}

func (h *Hub) unregister(c *Client) {
	// Всё сохраняем до удаления из списка (выход игрока из игры).
	h.savePositionOn(c)
	h.saveSessionOn(c)
	h.mu.Lock()
	delete(h.clients, c.id)
	players := h.snapshotLocked()
	h.mu.Unlock()
	h.broadcast(Message{Type: "player_left", ID: c.id, Nick: c.nick})
	// Обновлённый список игроков — всем оставшимся.
	h.broadcast(Message{Type: "players", Players: players})
}

// snapshotLocked — копия списка игроков (вызывать под мьютексом).
func (h *Hub) snapshotLocked() []PlayerInfo {
	out := make([]PlayerInfo, 0, len(h.clients))
	for _, c := range h.clients {
		st, _ := c.state()
		out = append(out, PlayerInfo{ID: c.id, Nick: c.nick, State: st, Loc: c.getLoc()})
	}
	return out
}

func (h *Hub) snapshot() []PlayerInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.snapshotLocked()
}

// clientByID — безопасный доступ к клиенту под мьютексом.
func (h *Hub) clientByID(id string) *Client {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.clients[id]
}

// setLevelForCharacter — обновить серверный уровень онлайн-персонажа после
// сохранения прогресса (PUT /api/character): уровень нужен мобам для агро
// (aggroInterest), клиент его не присылает — только источник из БД.
func (h *Hub) setLevelForCharacter(charID int64, level int) {
	if charID == 0 {
		return
	}
	h.mu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		if c.accountID == charID {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range clients {
		c.mu.Lock()
		c.st.Level = level
		c.mu.Unlock()
	}
}

// setEquippedForCharacter — обновить кэш визуала экипировки онлайн-персонажа
// после сохранения инвентаря (PUT /api/inventory). Кэш живёт в
// Client, следующий тик broadcastTick разошлёт новое состояние соседям —
// как в WoW: сменил шмот, окружающие увидели без реконнекта.
func (h *Hub) setEquippedForCharacter(charID int64, inventoryJSON string) {
	if charID == 0 || h == nil {
		return
	}
	var inv struct {
		Equipped map[string]string `json:"equipped"`
	}
	if err := json.Unmarshal([]byte(inventoryJSON), &inv); err != nil {
		return
	}
	eq := sanitizeEquipped(inv.Equipped)
	h.mu.RLock()
	clients := make([]*Client, 0, 4)
	for _, c := range h.clients {
		if c.accountID == charID {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range clients {
		c.mu.Lock()
		c.charEquipped = eq
		c.mu.Unlock()
	}
}

// trySend — неблокирующая отправка в очередь клиента: переполненная очередь
// означает медленного клиент — просто пропускаем, цикл рассылки не ждёт.
func trySend(c *Client, msg Message) {
	select {
	case c.send <- msg:
	default:
	}
}

// sendTo отправляет сообщение конкретному клиенту (по ID).
func (h *Hub) sendTo(id string, msg Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if c, ok := h.clients[id]; ok {
		trySend(c, msg)
	}
}

// --- PvP между враждебными фракциями ----------------------------------------

const (
	// pvpMaxRange — предельная дистанция PvP-попадания (дальше оружия и
	// пси-удара; защита от «удара через всю карту»).
	pvpMaxRange = 260.0
	// pvpMaxDamage — потолок одного PvP-удара (античит: клиент шлёт урон сам).
	pvpMaxDamage = 500.0
	// pvpKillXP — опыт за убийство игрока враждебной фракции.
	pvpKillXP = 80.0
	// pvpCreditWindow — окно, в течение которого смерть жертвы засчитывается
	// последнему PvP-атакующему (после — убийство не кем-то не засчитано).
	pvpCreditWindow = 20 * time.Second
	// fxCountMax — потолок боевых эффектов в секунду на одного клиента
	// (шквал огня — ~18 выстр/с; запас на гранаты/ближний бой, флуд режем).
	fxCountMax = 25
)

// pvpHit — игрок from попал по игроку targetID. Сервер валидирует:
// фракции различны и не пусты, оба живы, дистанция в пределах pvpMaxRange.
// Жертве уходит player_damaged
// (source = ID атакующего), урон применяется её клиентом как обычно
// (броня снижает). Смерть жертвы детектится в setState — туда же
// уходит награда убийце (pvp_kill).
// pvpLogEvery — минимальный интервал логов отброшенных PvP-ударов одного
// клиента (защита лога от флуда при спаме pvp_hit; пишется только в читающей
// горутине атакующего — мьютекс не нужен).
const pvpLogEvery = 2 * time.Second

// logPvpReject — объяснение, почему удар отброшен (отладка PvP). Троттлинг:
// не чаще одного сообщения на pvpLogEvery по каждому атакующему.
func logPvpReject(from, target *Client, why string) {
	now := time.Now()
	if now.Sub(from.pvpLogAt) < pvpLogEvery {
		return
	}
	from.pvpLogAt = now
	log.Printf("pvp reject: %s -> %s: %s", from.nick, target.nick, why)
}

func (h *Hub) pvpHit(from *Client, targetID string, amount float64) {
	if amount > pvpMaxDamage {
		amount = pvpMaxDamage
	}
	target := h.clientByID(targetID)
	if target == nil || target == from {
		return
	}
	// PvP только внутри одной карты: координаты Кузни локальные, и игрок
	// с main не должен попадать по «той же точке» в другой локации.
	if fromLoc, targetLoc := from.getLoc(), target.getLoc(); fromLoc != targetLoc {
		logPvpReject(from, target, "разные локации ("+fromLoc+" vs "+targetLoc+")")
		return
	}
	fromF, targetF := from.getFaction(), target.getFaction()
	// PvP только между враждебными фракциями; анонимы (без персонажа) не воюют.
	if fromF == "" || targetF == "" || fromF == targetF {
		logPvpReject(from, target, "фракции пустые/одинаковые ("+fromF+" vs "+targetF+")")
		return
	}
	fst, ok1 := from.state()
	tst, ok2 := target.state()
	if !ok1 || !ok2 || fst.HP <= 0 || tst.HP <= 0 {
		logPvpReject(from, target, "мёртвые/не вошли в мир")
		return
	}
	// Полоса баз PvP не ограничивает (решение: «убрать защиту зоны совсем») —
	// воевать можно везде, включая базы; baseZone остаётся только для мобов.
	dx, dz := tst.X-fst.X, tst.Z-fst.Z
	if dx*dx+dz*dz > pvpMaxRange*pvpMaxRange {
		logPvpReject(from, target, fmt.Sprintf("дистанция %.0f > %.0f", math.Sqrt(dx*dx+dz*dz), pvpMaxRange))
		return
	}
	// Запоминаем последнего атакующего жертвы (для награды за убийство).
	target.mu.Lock()
	target.pvpAt = from.id
	target.pvpHitAt = time.Now()
	target.mu.Unlock()
	trySend(target, Message{
		Type: "player_damaged", ID: target.id, Amount: amount, Source: from.id,
	})
}

// --- Реле боевых эффектов (fx) ----------------------------------------------

// fxKinds — допустимые виды эффектов (белый список).
var fxKinds = map[string]bool{"shoot": true, "melee": true, "grenade": true, "ability": true}

// clampFx — отсечь NaN/Inf и зажать координаты в пределах карты.
func clampFx(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < -500 {
		return -500
	}
	if v > 500 {
		return 500
	}
	return v
}

// relayFx — разослать боевой эффект игрока клиентам ТОЙ ЖЕ локации в радиусе
// AOI от отправителя, кроме него самого (своё оружие клиент рисует локально).
// Экономия: при 500 игроках эффект видят только те, кто рядом («смотрят на
// игрока»); координаты main и forge не смешиваются.
func (h *Hub) relayFx(from *Client, ev FxEvent) {
	if !fxKinds[ev.Kind] {
		return
	}
	// Rate-limit: потолок fxCountMax эффектов в секунду на клиента
	// (поля пишет только читающая горутина этого клиента — мьютекс не нужен).
	now := time.Now()
	if now.Sub(from.fxWindow) >= time.Second {
		from.fxWindow = now
		from.fxCount = 0
	}
	from.fxCount++
	if from.fxCount > fxCountMax {
		return
	}
	st, ok := from.state()
	if !ok {
		return // ещё не вошёл в мир — эффекты не релеем
	}
	ev.X, ev.Y, ev.Z = clampFx(ev.X), clampFx(ev.Y), clampFx(ev.Z)
	ev.EX, ev.EY, ev.EZ = clampFx(ev.EX), clampFx(ev.EY), clampFx(ev.EZ)
	ev.Yaw = clampFx(ev.Yaw)
	cx, cz := st.X, st.Z
	fromLoc := from.getLoc()
	r2 := aoiRadius * aoiRadius
	h.mu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		if c == from {
			continue
		}
		cst, seen := c.state()
		if !seen || c.getLoc() != fromLoc {
			continue
		}
		dx, dz := cst.X-cx, cst.Z-cz
		if dx*dx+dz*dz <= r2 {
			trySend(c, Message{Type: "fx", ID: from.id, Fx: &ev})
		}
	}
}

// broadcast рассылает сообщение всем клиентам. Только для редких событий
// (чат, вход/выход игрока) — не для горячего пути синхронизации позиций.
func (h *Hub) broadcast(msg Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		trySend(c, msg)
	}
}

// broadcastLocation — рассылка ТОЛЬКО клиентам одной локации мира (c.getLoc).
// События мира (крики босса, результаты ивентов) привязаны к локации, где
// идут: игроки Кузни «Горн» (forge) не получают тексты и состояния с main.
func (h *Hub) broadcastLocation(loc string, msg Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		if c.getLoc() == loc {
			trySend(c, msg)
		}
	}
}

// broadcastWorldFiltered — состояние мира (погода) не уходит на вторую землю.
func (h *Hub) broadcastWorldFiltered(snap WorldState) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		s := snap
		if c.inForest() {
			s.Weather = ""
			s.WeatherLeft = 0
			s.Intensity = 0
		}
		trySend(c, Message{Type: "world", World: &s})
	}
}

// broadcastEventFiltered — мировой бафф ритуала не действует на второй земле.
func (h *Hub) broadcastEventFiltered(loc string, snap *EventState) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		if c.getLoc() != loc {
			continue
		}
		s := snap
		if s != nil && c.inForest() {
			cp := *s
			cp.BuffFaction = ""
			cp.BuffDmg = 0
			cp.BuffLeft = 0
			s = &cp
		}
		trySend(c, Message{Type: "event", Event: s})
	}
}

// playerSnap — снимок одного клиента на момент тика рассылки.
type playerSnap struct {
	c    *Client
	st   PlayerState
	seen bool   // получено ли хотя бы одно состояние от игрока
	loc  string // локация мира: main / forge (локальные координаты не смешиваем)
}

// broadcastTick — один тик пакетной рассылки (каждые 100 мс, 10 Гц):
//   - снимок состояний всех клиентов + пересборка AOI-сетки (500 вставок);
//   - каждому клиенту — ОДНО players_state только по игрокам в его AOI
//     (без него самого) и ОДНО enemies только по врагам в его AOI;
//   - отправка через канал — неблокирующая (см. trySend).
//
// Вместо O(N²) мгновенных state-сообщений на каждое чужое обновление —
// O(N) сообщений за тик: 500 игроков -> 1000 сообщений/тик (10k/сек).
func (h *Hub) broadcastTick() {
	// Список клиентов копируем быстро под RLock, дальше состояния берём
	// по одному (Client.mu), не удерживая мьютекс хаба.
	h.mu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for _, c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	snaps := make([]playerSnap, 0, len(clients))
	grid := newAOIGrid()
	for _, c := range clients {
		st, seen := c.state()
		snaps = append(snaps, playerSnap{c: c, st: st, seen: seen, loc: c.getLoc()})
		if seen {
			grid.insert(len(snaps)-1, st.X, st.Z)
		}
	}

	// players_state: только игроки СВОЕЙ локации в радиусе AOI, без самого
	// получателя. Локальные координаты Кузни (0..±78) иначе пересекались бы
	// с центром большой карты и показывали бы чужие аватары.
	for i := range snaps {
		s := &snaps[i]
		players := make([]PlayerInfo, 0, 8)
		for _, idx := range grid.within(s.st.X, s.st.Z) {
			o := &snaps[idx]
			if o.c == s.c || o.loc != s.loc {
				continue
			}
			players = append(players, PlayerInfo{ID: o.c.id, Nick: o.c.nick, State: o.st, Loc: o.loc})
		}
		trySend(s.c, Message{Type: "players_state", Players: players})
	}

	// enemies: каждый клиент получает только врагов в своём AOI.
	h.enemies.broadcastEnemies(snaps)
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// Прототип: принимаем подключения откуда угодно (в проде — checkOrigin).
	CheckOrigin: func(r *http.Request) bool { return true },
}

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 30 * time.Second
)

func serveWS(hub *Hub, w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("upgrade: %v", err)
		return
	}
	c := &Client{hub: hub, conn: conn, send: make(chan Message, 256)}
	c.id = hub.register(c)

	log.Printf("client %s connected (%s)", c.id, r.RemoteAddr)
	c.send <- Message{Type: "welcome", ID: c.id, Protocol: protocolVersion}

	go writePump(c)
	readPump(c)
}

func readPump(c *Client) {
	defer func() {
		c.hub.unregister(c)
		c.conn.Close()
		log.Printf("client %s (%s) disconnected", c.id, c.nick)
	}()
	c.conn.SetReadLimit(4096)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			log.Printf("bad json from %s: %v", c.id, err)
			continue
		}
		handleMessage(c, msg)
	}
}

func handleMessage(c *Client, msg Message) {
	switch msg.Type {
	case "join":
		if msg.Nick != "" {
			c.nick = msg.Nick
		} else {
			c.nick = c.id
		}
		// Локация мира клиента (пустая = "main"): main и forge — разные
		// системы координат. По loc фильтруются AOI, мобы/ИИ, PvP, события,
		// fx и сохранение позиции; события — см. broadcastLocation.
		c.mu.Lock()
		c.loc = msg.Loc
		c.mu.Unlock()
		// Токен привязывает WS-сессию к аккаунту — координаты
		// сохраняются в БД при выходе (задача «сохранение позиции»),
		// роль нужна для ГМ-команд (задача «роли»).
		if msg.Token != "" && c.hub.sess != nil {
			if id, role, ok := c.hub.sess.accountRole(msg.Token); ok {
				c.accountID = id
				c.mu.Lock()
				c.role = role
				c.mu.Unlock()
			}
			// Все операции с БД идут по ID персонажа: сессия хранит выбранного
			// персонажа (или первого для старых токенов).
			if c.hub.store != nil {
				if _, charID, ok := c.hub.sess.character(msg.Token, c.hub.store); ok && charID != 0 {
					c.accountID = charID
				}
			}
		}
		// Фракция и уровень персонажа — фракция нужна ивентам (обряд подавляют
		// только Спейс Марины), уровень — агро мобов (aggroInterest).
		if c.accountID != 0 && c.hub.store != nil {
			if ch, err := c.hub.store.GetCharacter(c.accountID); err == nil {
				var inv struct {
					Equipped map[string]string `json:"equipped"`
				}
				if ch.Inventory != "" {
					_ = json.Unmarshal([]byte(ch.Inventory), &inv)
				}
				c.mu.Lock()
				c.faction = ch.Faction
				c.st.Level = ch.Level
				c.charFaction = ch.Faction
				c.charClass = ch.ClassID
				c.charArmor = ch.ArmorColor
				c.charEquipped = sanitizeEquipped(inv.Equipped)
				c.mu.Unlock()
			}
		}
		log.Printf("client %s joined as %q (account #%d)", c.id, c.nick, c.accountID)
		c.hub.broadcast(Message{Type: "player_joined", ID: c.id, Nick: c.nick})
		c.hub.broadcast(Message{Type: "players", Players: c.hub.snapshot()})
		// Текущее состояние ивентов мира — только вошедшему
		// (пустое событие сбросит состояние на клиенте).
		if c.hub.events != nil {
			c.hub.events.sendTo(c)
		}
		// Точка захвата (владелец из event_sites) — тоже только вошедшему:
		// клиент сразу знает, чья это точка (красный Хаос / синий Империум).
		if c.hub.capture != nil {
			c.hub.capture.sendTo(c)
		}
		// Время суток и погода — тоже только вошедшему: клиент сразу знает
		// текущий час и не дожидается первого тика.
		if c.hub.world != nil {
			c.hub.world.sendTo(c)
		}
	case "chat":
		if msg.Text == "" {
			return
		}
		// ГМ-команды (роль 2): текст с точки «.» НЕ попадает в общий чат,
		// а исполняется как инструмент (создание/удаление мобов в БД).
		if strings.HasPrefix(msg.Text, ".") && c.isGM() {
			c.hub.handleGMCommand(c, msg.Text)
			return
		}
		log.Printf("[%s] %s", c.nick, msg.Text)
		// Позиция отправителя — чтобы облачко реплики появилось у всех,
		// даже у тех, чей аватар говорящего ещё не создан (нет в AOI).
		var pos []float64
		if st, ok := c.state(); ok {
			pos = []float64{st.X, st.Z}
		}
		c.hub.broadcast(Message{
			Type: "chat", ID: c.id, Nick: c.nick, Text: msg.Text,
			TS: time.Now().UnixMilli(), Pos: pos, Loc: c.getLoc(),
		})
	case "state":
		// Только сохраняем состояние у клиента — рассылка пачкой
		// по тику 10 Гц (см. Hub.broadcastTick).
		if msg.State != nil {
			c.setState(*msg.State)
		}
		// Состояние боя (HP/мана/патроны/труп) хранится отдельно от AOI:
		// оно попадёт в БД при выходе игрока и восстановится при входе.
		if len(msg.Session) > 0 {
			if s, ok := normalizeSessionState(msg.Session); ok {
				c.mu.Lock()
				c.session = s
				c.hasSession = true
				c.mu.Unlock()
			}
		}
	case "enemy_hit":
		// Клиент сообщил об уроне по врагу. Мобы принадлежат большой карте:
		// из Кузни по ним бить нельзя (там своих серверных мобов нет).
		// ID отправителя идёт в моб: выстреливший — цель его агрессии.
		if c.getLoc() == "main" && msg.ID != "" && msg.Amount > 0 {
			// Гвардия Империума дружественна игрокам SM — пули проходят мимо,
			// а не снимают ей HP (сервер не верит клиенту в «своих» целях).
			if fac := c.getFaction(); fac != "" &&
				c.hub.enemies.enemyFaction(msg.ID) == fac {
				break
			}
			// no_credit (турель/ловушка) не даёт права на лут и XP.
			c.hub.enemies.damage(msg.ID, msg.Amount, c.id, !msg.NoCredit)
		}
	case "capture_point":
		// Клиент хочет захватить точку: сервер проверяет круг и записывает
		// владельца в БД (event_sites.owner). Повторный захват той же фракцией
		// — отказ; нейтральную или вражескую точку можно перебить.
		if c.getLoc() == "main" && c.hub.capture != nil {
			c.hub.capture.capture(c, msg.Faction)
		}
	case "pvp_hit":
		// Клиент попал по игроку враждебной фракции — валидация на сервере.
		if msg.ID != "" && msg.Amount > 0 {
			c.hub.pvpHit(c, msg.ID, msg.Amount)
		}
	case "fx":
		// Боевой эффект игрока — реле соседям в AOI (кроме отправителя).
		if msg.Fx != nil {
			c.hub.relayFx(c, *msg.Fx)
		}
	case "equip_item":
		handleEquipItem(c, msg)
	case "unequip_item":
		handleUnequipItem(c, msg)
	case "delete_item":
		handleDeleteItem(c, msg)
	case "reload_weapon":
		handleReloadWeapon(c, msg)
	case "leave":
		c.conn.Close()
	}
}

// ItemDef — определение предмета из item_template (для валидации).
type ItemDef struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Type             string `json:"type"`
	Slot             string `json:"slot"`
	ClassRestriction string `json:"class_restriction"`
	Stackable        bool   `json:"stackable"`
}

// ItemDef — получить определение предмета из хранилища (если метод существует).
// Если метода ItemDef нет в Storage интерфейсе, возвращаем пустой результат.
func (h *Hub) itemDefStore(itemID string) (ItemDef, bool) {
	if h.store == nil {
		return ItemDef{}, false
	}
	items, err := h.store.Items()
	if err != nil {
		return ItemDef{}, false
	}
	for _, it := range items {
		if it.ID == itemID {
			return ItemDef{
				ID:               it.ID,
				Name:             it.Name,
				Type:             it.Type,
				Slot:             it.Slot,
				ClassRestriction: it.ClassRestriction,
				Stackable:        it.Stackable,
			}, true
		}
	}
	return ItemDef{}, false
}

func writePump(c *Client) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteJSON(msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// --- REST -------------------------------------------------------------------

func apiPlayers(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"players": hub.snapshot(),
		})
	}
}

func apiHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"ts":     time.Now().UnixMilli(),
	})
}

// flagPassed — был ли флаг явно задан в командной строке.
func flagPassed(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func main() {
	addr := flag.String("addr", ":8080", "адрес HTTP/WS сервера")
	db := flag.String("db", os.Getenv("DATABASE_URL"), "DSN PostgreSQL (пусто = JSON-файл)")
	data := flag.String("data", "data/w40k.json", "путь к JSON-хранилищу (fallback без БД)")
	logFile := flag.String("logfile", "", "файл лога (пусто = только консоль)")
	aoi := flag.Float64("aoi", aoiRadius, "радиус AOI в метрах: позиции игроков и врагов рассылаются только вблизи")
	nav := flag.Bool("nav", false, "расчёт навмеша: сетка из heightmap + отчёт/визуализация, затем выход")
	flag.Parse()
	// Запуск из корня проекта (или двойной щелчок по .exe) не должен создавать
	// новый пустой data/w40k.json рядом с проектом — берём хранилище рядом
	// с исполняемым файлом, если оно там есть. Явно заданный -data не трогаем.
	if !flagPassed("data") && *data == "data/w40k.json" {
		if _, err := os.Stat(*data); err != nil {
			if exe, e := os.Executable(); e == nil {
				p := filepath.Join(filepath.Dir(exe), *data)
				if _, e2 := os.Stat(p); e2 == nil {
					*data = p
					log.Printf("хранилище: %s", p)
				}
			}
		}
	}
	aoiRadius = *aoi

	// Лог в файл (кроме консоли), если задан -logfile: сервер без него пишет
	// только в stderr, и при запуске через двойной щелчок логи не видны.
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			log.Printf("не удалось открыть лог-файл %s: %v", *logFile, err)
		} else {
			log.SetOutput(io.MultiWriter(os.Stderr, f))
			log.Printf("лог пишется в %s (и в консоль)", *logFile)
		}
	}

	// Хранилище: PostgreSQL, если задан DSN, иначе JSON-файл.
	var store Storage = mustJSONStore(*data)
	if *db != "" {
		pg, err := NewPostgresStore(*db)
		if err != nil {
			log.Printf("PostgreSQL недоступен (%v) — работаю на JSON-хранилище %s", err, *data)
		} else {
			store = pg
			log.Printf("PostgreSQL подключён, схема создана")
		}
	} else {
		log.Printf("DATABASE_URL не задан — файловое хранилище: %s", *data)
	}

	// Режим -nav: расчёт навмеша (navtool.go) и выход без старта сервера.
	// Сиды нужны, чтобы в расчёт попали свежие спавны/укрытия/площадки.
	if *nav {
		if _, ok := store.(*JSONStore); ok {
			seedMobSpawns(store)
			seedObstacles(store)
			seedEventSites(store)
		} else {
			log.Printf("навмеш: статические данные берутся из БД (server/seed_data.sql)")
		}
		if !runNavTool(store) {
			os.Exit(1)
		}
		return
	}

	hub := newHub()
	sess := newSessions()
	hub.store = store
	hub.sess = sess

	// Сид дефолтных настроек в БД (идемпотентно, не трогает заданные значения).
	// Каталог предметов: кэш читается из хранилища. В PostgreSQL-режиме
	// шаблоны должны быть залиты SQL-файлом server/item_template.sql.
	seedItems(store)
	// Правила дропа: кэш читается из mob_loot/reference_loot один раз при старте.
	reloadLootCache(store)
	// Сервер НЕ пишет статические данные в БД при запуске. Для PostgreSQL
	// они применяются отдельно: psql -f server/seed_data.sql.
	// В dev-режиме без БД данные остаются в локальном JSON-файле.
	if _, ok := store.(*JSONStore); ok {
		seedSettings(store)
		seedMobs(store)
		seedMobSpawns(store)
		seedObstacles(store)
		seedEventSites(store)
	} else {
		log.Printf("PostgreSQL: статические данные не записываются (server/seed_data.sql)")
	}

	// Типы монстров и точки спавна — из БД (mobs/mob_spawns).
	if err := hub.enemies.loadDefs(); err != nil {
		log.Printf("монстры: загрузка из БД не удалась: %v", err)
	}
	// Серверный навмеш: сетка проходимости из рельефа + укрытий (world_obstacles).
	hub.enemies.buildNav()
	// Спавн врагов и общий тик 10 Гц: ИИ врагов + пакетная AOI-рассылка
	// (одно players_state и одно enemies на клиента за тик — см. broadcastTick).
	// Раз в 30 секунд — перечитывание mobs/mob_spawns: новый монстр в БД
	// появляется у всех игроков без рестарта сервера.
	hub.enemies.spawnInitial()

	// Мировые ивенты («Ритуал культистов»): восстановление из БД (время
	// начала/завершения) + фоновый тик 1 Гц: расписание, прогресс, рассылка.
	hub.events = newEventManager(hub, store)
	hub.events.recover(time.Now())
	go hub.events.run()

	// Точка захвата в центре карты: площадка kind='capture' в event_sites,
	// владелец — в колонке owner (кто взял: красный Хаос / синий Империум).
	hub.capture = newCaptureManager(hub, store)

	// Время суток и погода (метель): серверный источник истины, тик 1 Гц,
	// снимок уходит всем клиентам (тип world).
	hub.world = newWorldManager(hub, store)
	go hub.world.run()

	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		ticks := 0
		for range ticker.C {
			hub.enemies.tick()
			hub.broadcastTick()
			// Перечитывание монстров из БД каждые 30 секунд: админ добавил
			// нового монстра (INSERT в mobs/mob_spawns) — он появится у всех.
			ticks++
			if ticks%300 == 0 {
				hub.enemies.reloadDefs()
				// Точка захвата: подхватить владельца, которого сменили
				// в БД (например, админ вернул точку в нейтральное состояние).
				if hub.capture != nil {
					hub.capture.reload()
					hub.capture.broadcast()
				}
			}
		}
	}()

	// Периодическое сохранение координат онлайн-игроков (страховка:
	// обычно позиция сохраняется при выходе в unregister).
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			hub.mu.RLock()
			clients := make([]*Client, 0, len(hub.clients))
			for _, c := range hub.clients {
				clients = append(clients, c)
			}
			hub.mu.RUnlock()
			for _, c := range clients {
				hub.savePositionOn(c)
				hub.saveSessionOn(c) // и на случай падения сервера, а не только выхода
			}
		}
	}()

	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		serveWS(hub, w, r)
	})
	http.HandleFunc("/api/players", apiPlayers(hub))
	http.HandleFunc("/api/health", apiHealth)
	http.HandleFunc("/api/events", apiEvents(store))
	http.HandleFunc("/api/register", apiRegister(store, sess))
	http.HandleFunc("/api/login", apiLogin(store, sess))
	http.HandleFunc("/api/character", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiGetCharacter(store, sess)(w, r)
		case http.MethodPost:
			apiCreateCharacter(store, sess)(w, r)
		case http.MethodPut:
			apiSaveProgression(store, sess, hub)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	// Несколько персонажей на аккаунт: список и выбор активного после логина.
	http.HandleFunc("/api/characters", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiListCharacters(store, sess)(w, r)
		case http.MethodPost:
			apiSelectCharacter(store, sess)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	http.HandleFunc("/api/talents", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			apiSaveTalents(store, sess)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	http.HandleFunc("/api/quests", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiGetQuests(store)(w, r)
		case http.MethodPut:
			apiSaveQuestState(store, sess)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	// PUT /api/npcs/positions — ГМ сохраняет положения квестодателей в БД.
	http.HandleFunc("/api/npcs/positions", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			apiSaveNPCPositions(store, sess)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	// PUT /api/inventory — инвентарь персонажа в БД (задача «сумки/деньги
	// в БД»): золото, сумки и экипировка хранятся на сервере, клиент держит
	// только локальную копию-кэш.
	http.HandleFunc("/api/inventory", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			apiSaveInventory(store, sess, hub)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	// GET /api/items — все предметы (item_template): хлам из дропа мобов
	// (drop_weight) и экипировка. Публично.
	http.HandleFunc("/api/items", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiGetItems(store)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	// GET /api/mobs — типы монстров (таблица mobs): статы/награда/внешний
	// вид тел из примитивов. Публично.
	http.HandleFunc("/api/mobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiGetMobs(store)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})
	http.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			apiGetSettings(store)(w, r)
		case http.MethodPut:
			apiPutSettings(store, sess)(w, r)
		default:
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
		}
	})

	log.Printf("W40K server listening on %s (ws://%s/ws)", *addr, *addr)
	if err := http.ListenAndServe(*addr, nil); err != nil {
		log.Fatal(err)
	}
}
