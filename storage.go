// Хранилище данных MMO-сервера: аккаунты и персонажи.
//
// Два бэкенда под общим интерфейсом Storage:
//   - PostgresStore — продакшн (PostgreSQL), включается флагом -db или DATABASE_URL.
//   - JSONStore    — файловое хранилище для разработки, когда PostgreSQL недоступен.
//
// Схема PostgreSQL создаётся автоматически при старте (идемпотентная миграция).
package main

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lib/pq"          // драйвер PostgreSQL
	"golang.org/x/crypto/bcrypt" // хеши паролей
)

var (
	ErrNotFound = errors.New("не найдено")
	ErrExists   = errors.New("уже существует")
)

// Account — аккаунт входа (логин/пароль).
type Account struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	// Роль аккаунта (задача «роли»): 1 = игрок, 2 = ГМ. ГМ может создавать
	// NPC/мобов на карте через чат-команды (запись в БД).
	Role int `json:"role"`
}

// Character — персонаж MMO: фракция, класс, кастомизация и прогрессия.
// ID — стабильный id персонажа (первичный ключ таблицы characters): на один
// аккаунт может приходиться несколько персонажей, все игровые данные
// (прогресс/квесты/инвентарь/позиция) ключуются по ID, а не по аккаунту.
type Character struct {
	ID         int64  `json:"id"`
	AccountID  int64  `json:"account_id"`
	Name       string `json:"name"`
	Faction    string `json:"faction"`     // "sm" | "chaos"
	ClassID    string `json:"class_id"`    // id класса, см. player_class.gd
	ArmorColor string `json:"armor_color"` // hex-цвет брони из кастомизации
	Level      int    `json:"level"`
	XP         int    `json:"xp"`
	Captures   int    `json:"captures"`
	// Таланты персонажа в JSON: {"tactical": {"iron_will": 2}}.
	// Пустая строка нормализуется в "{}".
	Talents string `json:"talents"`
	// Состояние квестов персонажа в JSON: {active:{id:[прогресс]}, done:[id]}.
	// Пустая строка нормализуется в "{}".
	Quests string `json:"quests"`
	// Инвентарь персонажа в JSON: {gold, bags:[{id,count}|null], equipped:{}}.
	// Сумки, золото и экипировка живут в БД (как в WoW) — см. REST
	// /api/inventory. Пустая строка нормализуется в "{}".
	Inventory string `json:"inventory"`
	// Запас патронов оружия (не хранится в сумке — отдельное поле персонажа).
	Ammo int `json:"ammo"`
	// Подфракция (Орден / Легион / Полк) — выбирается при создании.
	SubFaction string `json:"subfaction"`
	// Путь к 3D-модели персонажа из res://assets/models/dow2/.
	ModelPath string `json:"model_path"`
	// Последняя позиция (задача «сохранение координат при выходе»).
	PosX   float64 `json:"pos_x"`
	PosY   float64 `json:"pos_y"`
	PosZ   float64 `json:"pos_z"`
	PosYaw float64 `json:"pos_yaw"`
	HasPos bool    `json:"has_pos"` // была ли сохранена позиция
	// Состояние боя на момент выхода (HP/мана/патроны/смерть/труп). JSON
	// вида {"state":0,"hp":80,"mana":50,"weapon_slot":0,"ammo":[[30,180],[30,180]],
	//       "corpse":[x,y,z],"loc":"main"} — источник истины на сервере.
	SessionState string `json:"session_state"`
}

// GameEvent — журнал определённого запуска ивента. УСТАРЕЛО: расписание больше
// не пишет новые строки (без спама в таблице events) — ивенты живут в
// фиксированных площадках event_sites (см. EventSite). Структура сохранена
// для чтения старых данных файловым хранилищем.
type GameEvent struct {
	ID         int64      `json:"id"`
	Type       string     `json:"type"`   // "ritual"
	Status     string     `json:"status"` // "active" | "completed" | "failed"
	Site       string     `json:"site"`   // площадка (Варп-рифт и др.)
	X          float64    `json:"x"`
	Z          float64    `json:"z"`
	Radius     float64    `json:"radius"`
	Progress   float64    `json:"progress"` // итоговый прогресс 0..1
	Result     string     `json:"result"`   // "chaos_buff" | "timeout" | "cultists_slain"
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"` // nil — ещё идёт
}

// EventSite — площадка мирового ивента (таблица event_sites, WoW-стиль):
// ФИКСИРОВАННАЯ запись «здесь происходят ивенты». Сервер подтягивает их сам,
// а состояние старта/финиша пишется ОБНОВЛЕНИЕМ этой же строки — новые записи
// в БД не плодятся. Клиентам отдаётся как есть (GET /api/events → sites).
//
//	Kind       — "ritual" (ритуал культистов) | "bombing" (огневая поддержка)
//	             | "boss" (мир-босс) | "capture" (точка захвата, вне ротации);
//	IntervalSec — кулдаун площадки после завершения, сек;
//	Status     — "idle" | "active" (в БД), состояние текущего запуска.
type EventSite struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	Name        string     `json:"name"`
	X           float64    `json:"x"`
	Z           float64    `json:"z"`
	Radius      float64    `json:"radius"`
	IntervalSec float64    `json:"interval_sec"`
	Enabled     bool       `json:"enabled"`
	Status      string     `json:"status"` // "idle" | "active"
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	LastResult  string     `json:"last_result,omitempty"`
	// Owner — кто взял точку захвата (kind='capture'): "" | "sm" | "chaos".
	// Пишется при захвате, читается при старте сервера — после рестарта
	// точка остаётся взятой той же фракцией.
	Owner string `json:"owner,omitempty"`
}

// Quest — определение квеста из БД (содержимое, порядок и цепочки).
//
//   - NPCID — ID квестодателя, назначается в инспекторе NPC (quests.npc_id);
//   - SortOrder — порядок квестов у одного NPC;
//   - MinLevel — уровень персонажа, с которого квест виден;
//   - PrevQuest — предыдущий квест цепочки ("" — первый; может лежать у
//     другого NPC — цепочка пересекает квестодателей).
//   - Objectives/Rewards — JSON-строки (массив целей и награда).
type Quest struct {
	ID          string `json:"id"`
	NPCID       string `json:"npc_id"`
	SortOrder   int    `json:"sort_order"`
	MinLevel    int    `json:"min_level"`
	PrevQuest   string `json:"prev_quest"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Objectives  string `json:"objectives"`
	Rewards     string `json:"rewards"`
}

// NPC — данные квестодателя в БД (таблица npcs).
//
//   - ID — ID квестодателя: == quests.npc_id == npc_id в инспекторе
//     NPC (Scene/QuestNPC.tscn);
//   - Name — имя NPC (подставляется над головой и в диалоге; пусто —
//     берётся display_name из сцены);
//   - Greeting — фраза NPC, когда нечего предложить (пусто — текст
//     по умолчанию на клиенте);
//   - ModelPath/HeadModel/WeaponModel — 3D-модели тела/головы/оружия из
//     res://assets/models/dow2/ (пусто — каталог по фракции/классу);
//   - WeaponLook — силуэт оружия (bolter/chainsword/heavy_bolter/staff/...);
//   - Faction/ClassID — фракция и класс (sm|chaos, tactical|assault|...);
//   - ArmorColor — цвет брони (#RRGGBB, пусто — золото по умолчанию);
//   - Scale — множитель роста (1.0 — обычный).
type NPC struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Greeting    string  `json:"greeting"`
	ModelPath   string  `json:"model_path"`
	HeadModel   string  `json:"head_model"`
	WeaponModel string  `json:"weapon_model"`
	WeaponLook  string  `json:"weapon_look"`
	Faction     string  `json:"faction"`
	ClassID     string  `json:"class_id"`
	ArmorColor  string  `json:"armor_color"`
	Scale       float64 `json:"scale"`
	// Положение NPC в мире — правится ГМ-инструментом и хранится в БД.
	PosX float64 `json:"pos_x"`
	PosY float64 `json:"pos_y"`
	PosZ float64 `json:"pos_z"`
}

// Item — DTO предмета в старом формате API (данные из item_template): хлам/материалы,
// которые падают с мобов, и экипировка.
//
//   - Type — "junk"|"material"|"misc"|"weapon"|"armor";
//   - Slot — слот брони ("head"|"chest"|"feet", иначе пусто);
//   - Dmg/Armor/HP — характеристики экипировки;
//   - DropWeight — вес в дроп-пуле с мобов (0 — предмет не падает сам
//     по себе; экипировка падает отдельной механикой по редкости);
//   - DropMin/DropMax — сколько штук падает (для стаков хлама).
type Item struct {
	ID                string  `json:"id"`
	Entry             int     `json:"entry"`
	Name              string  `json:"name"`
	Description       string  `json:"description,omitempty"`
	Icon              string  `json:"icon"`
	IconPath          string  `json:"icon_path"`
	ModelPath         string  `json:"model_path"`
	// Многочастная экипировка (набор брони): один предмет может состоять из
	// нескольких GLB (левый + правый наплечник и т.п.). ModelPath остаётся
	// основным/одиночным путём для совместимости.
	Models     []string `json:"models,omitempty"`
	Bone       string   `json:"bone,omitempty"`       // кость крепления (метаданные)
	ArmorSet   string   `json:"armor_set,omitempty"`  // id набора брони
	WeaponLook string   `json:"weapon_look,omitempty"` // силуэт оружия набора
	// Части, уже входящие в юнит-модель DoW (space_marine.glb и т.п.):
	// RigModel — путь к GLB со скелетом/анимациями, Mesh/Meshes — имена
	// мешей внутри него (показываются/скрываются по слоту экипировки).
	RigModel string   `json:"rig_model,omitempty"`
	Mesh     string   `json:"mesh,omitempty"`
	Meshes   []string `json:"meshes,omitempty"`
	// RequiresLook — часть показывается только с оружием этого силуэта
	// (например, лента тяжёлого болтера — только с heavy_bolter).
	RequiresLook string   `json:"requires_look,omitempty"`
	Type     string   `json:"type"`
	Rarity            string  `json:"rarity"`
	Slot              string  `json:"slot"`
	ClassRestriction  string  `json:"class_restriction"`
	Stackable         bool    `json:"stackable"`
	Dmg               int     `json:"dmg"`
	Armor             int     `json:"armor"`
	HP                int     `json:"hp"`
	ReqLevel          int     `json:"req_level"`
	ItemLevel         int     `json:"item_level"`
	WeaponSpeed       float64 `json:"weapon_speed"`
	DropWeight        float64 `json:"drop_weight"`
	DropChancePercent float64 `json:"drop_chance_percent"`
	DropMin           int     `json:"drop_min"`
	DropMax           int     `json:"drop_max"`
	Quality           int     `json:"quality"`
	InventoryType     int     `json:"inventory_type"`
	MaxStack          int     `json:"max_stack"`
	IconFileDataID    *int    `json:"icon_file_data_id,omitempty"`
	DisplayID         *int    `json:"display_id,omitempty"`
	IsSoulbound       bool    `json:"is_soulbound"`
}

// Mob — тип монстра в БД (таблица mobs): статы ИИ, награда и внешний вид.
//
//   - KillTag — тип для квестовых kill-целей (поле enemy_type на клиенте);
//   - Speed/Aggro/Melee*/Ranged*/AttackCD — параметры серверного ИИ;
//   - RespawnSec — через сколько секунд точка спавна оживает после смерти;
//   - Color/EyeColor/Scale — внешний вид тела из примитивов на клиенте
//     (цвет хитина, цвет глаза, масштаб).
type Mob struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Rarity       string  `json:"rarity"`        // normal|rare|elite: цвет имени, объявление в чате, бонус дропа
	Model        string  `json:"model"`         // путь к сцене-модели; пусто — примитивы (клиент)
	WanderRadius float64 `json:"wander_radius"` // патруль территории, м (0 — стоит на месте)
	Level        int     `json:"level"`         // уровень монстра (имя над головой, затухание опыта)
	HP           int     `json:"hp"`
	XP           int     `json:"xp"`
	KillTag      string  `json:"kill_tag"`
	// Faction — кто дружественен этому мобу: sm|chaos|tyranid (пусто — нейтрал).
	// Игроки своей фракции не агрятся, мобы другой фракции — цели для боя.
	Faction      string  `json:"faction"`
	Speed        float64 `json:"speed"`
	Aggro        float64 `json:"aggro"`
	MeleeRange   float64 `json:"melee_range"`
	MeleeDamage  float64 `json:"melee_damage"`
	RangedRange  float64 `json:"ranged_range"`
	RangedDamage float64 `json:"ranged_damage"`
	AttackCD     float64 `json:"attack_cd"`
	RespawnSec   int     `json:"respawn_sec"`
	Color        string  `json:"color"`
	EyeColor     string  `json:"eye_color"`
	Scale        float64 `json:"scale"`
	// Тексты/фразы моба — ТОЛЬКО из БД (задача «фразы мобов в БД»):
	// Yells — JSON-массив периодических криков (крик босса), YellDeath —
	// прощальный крик при гибели, YellEscape — при побеге с карты.
	Yells       []string `json:"yells,omitempty"`
	YellDeath   string   `json:"yell_death,omitempty"`
	YellEscaped string   `json:"yell_escaped,omitempty"`
}

// MobSpawn — точка спавна монстра (таблица mob_spawns).
//
//   - ID — стабильный ID инстанса для клиентов («e1», «e2», …);
//   - MobID — тип монстра (mobs.id). Много монстров = много строк:
//     админ INSERT-ит строки, сервер подхватывает их сам (без рестарта).
type MobSpawn struct {
	ID    string  `json:"id"`
	MobID string  `json:"mob_id"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Z     float64 `json:"z"`
	// RespawnChance — шанс появления при (ре)спавне точки (0..1). <=0 или
	// >=1 — всегда; 0.15 — редкий моб: при неудаче точка уходит в dormancy
	// и пробует снова через respawn_sec монстра.
	RespawnChance float64 `json:"respawn_chance"`
}

// Storage — интерфейс персистентности для аккаунтов и персонажей.
type Storage interface {
	CreateAccount(login, passHash string) (int64, error)
	// GetAccountByLogin возвращает (id, passHash, role, nil) или ErrNotFound.
	// Роль: 1 = игрок, 2 = ГМ (задача «роли»).
	GetAccountByLogin(login string) (int64, string, int, error)
	// GetCharacter возвращает персонажа по ID персонажа или ErrNotFound.
	GetCharacter(charID int64) (*Character, error)
	// ListCharacters — все персонажи аккаунта (для экрана выбора после логина).
	ListCharacters(accountID int64) ([]*Character, error)
	// CreateCharacter создаёт персонажа и заполняет c.ID.
	CreateCharacter(c *Character) error
	SaveProgression(charID int64, level, xp, captures int, classID string) error
	// SavePosition сохраняет последнюю позицию персонажа (при выходе).
	SavePosition(charID int64, x, y, z, yaw float64) error
	// SaveSessionState сохраняет состояние боя персонажа при выходе:
	// HP, ману, патроны, флаг смерти и координаты трупа (JSON-строка).
	SaveSessionState(charID int64, state string) error
	// SaveTalents записывает таланты персонажа (JSON-строка вида
	// {"tactical": {"iron_will": 2}}) в БД персонажа.
	SaveTalents(charID int64, talents string) error
	// SaveQuestState записывает состояние квестов персонажа
	// (JSON: {active:{id:[прогресс]}, done:[id]}) в таблицу player_quests
	// (журнал прогресса игрока, единственное место динамики квестов;
	// определения квестов читаются через Quests()).
	SaveQuestState(charID int64, state string) error
	// GetQuestState читает состояние квестов персонажа
	// (JSON: {active:{id:[прогресс]}, done:[id]}) из player_quests
	// (PostgreSQL) / Character.Quests (JSONStore).
	GetQuestState(charID int64) (string, error)
	// LoadInventory собирает инвентарь персонажа из item_instance +
	// character_inventory (золото/патроны — из characters.inventory).
	LoadInventory(charID int64) (InventoryState, error)
	// SyncInventory сверяет присланный снимок с БД в одной транзакции:
	// создаёт/двигает/удаляет item_instance и character_inventory,
	// проверяет max_stack, уникальность слотов и допустимость экипировки.
	SyncInventory(charID int64, state InventoryState, classID, faction string) (InventoryState, error)
	// ItemTemplates — все шаблоны предметов (item_template).
	ItemTemplates() ([]ItemTemplate, error)
	// Quests — все определения квестов, в порядке (npc_id, sort_order).
	Quests() ([]Quest, error)
	// CreateQuest добавляет определение квеста (ErrExists при дубле ID).
	CreateQuest(q *Quest) error
	// NPCs — все записи квестодателей (таблица npcs).
	NPCs() ([]NPC, error)
	// CreateNPC добавляет запись квестодателя (ErrExists при дубле ID).
	CreateNPC(n *NPC) error
	// UpdateNPCPosition сохраняет положение NPC в БД (ГМ-инструмент).
	// Возвращает ErrNotFound, если NPC с таким ID нет.
	UpdateNPCPosition(id string, x, y, z float64) error
	// Items — все определения предметов (item_template) в форме старого API,
	// по строковому id (slug).
	Items() ([]Item, error)
	// MobLoot — правила дропа с монстров (таблица mob_loot).
	MobLoot() ([]MobLoot, error)
	// ReferenceLoot — вложенные пулы дропа (таблица reference_loot).
	ReferenceLoot() ([]ReferenceLoot, error)
	// Mobs — все типы монстров (таблица mobs).
	Mobs() ([]Mob, error)
	// CreateMob добавляет тип монстра (ErrExists при дубле ID).
	CreateMob(m *Mob) error
	// MobSpawns — точки спавна монстров (таблица mob_spawns).
	MobSpawns() ([]MobSpawn, error)
	// CreateMobSpawn добавляет точку спавна (ErrExists при дубле ID).
	CreateMobSpawn(s *MobSpawn) error
	// DeleteMobSpawn удаляет точку спавна (ГМ-команда .npc del).
	// Возвращает ErrNotFound, если точки нет.
	DeleteMobSpawn(id string) error
	// Obstacles — препятствия мира для навмеша (таблица world_obstacles).
	Obstacles() ([]NavObstacle, error)
	// CreateObstacle добавляет препятствие (ErrExists при дубле ID; сид).
	CreateObstacle(o *NavObstacle) error
	// GetSettings возвращает все игровые настройки (ключ -> значение строкой).
	GetSettings() (map[string]string, error)
	// SetSetting записывает настройку (upsert: ключ создаётся или обновляется).
	SetSetting(key, value string) error
	// CreateEventSite — новая площадка ивента (WoW-стиль: одна запись на место,
	// где бывает ивент). Повторный INSERT с тем же ID → ErrExists.
	CreateEventSite(site *EventSite) error
	// EventSites — все площадки ивентов из БД (расписание и REST /api/events).
	EventSites() ([]EventSite, error)
	// SaveEventSiteOwner — записать владельца точки захвата (event_sites.owner):
	// "" — нейтрально, "sm" | "chaos" — фракция-владелец.
	SaveEventSiteOwner(siteID, owner string) error
	// SaveEventSiteState — обновить состояние площадки: status "active" —
	// старт (started_at = at, finished_at очищается), иначе — завершение
	// (finished_at = at, last_result = result). Новых строк не создаётся.
	SaveEventSiteState(siteID, status string, at time.Time, result string) error
}

// HashPassword / CheckPassword — bcrypt-обёртки.
func HashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
}

// mustJSONStore — файловое хранилище; fatal при нечитаемом файле.
func mustJSONStore(path string) *JSONStore {
	s, err := NewJSONStore(path)
	if err != nil {
		log.Fatalf("хранилище %s: %v", path, err)
	}
	return s
}

func CheckPassword(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// --- PostgreSQL --------------------------------------------------------------

// PostgresStore — персистентность в PostgreSQL.
type PostgresStore struct {
	db *sql.DB
}

func execDDL(db *sql.DB, query, label string) {
	if _, err := db.Exec(query); err != nil {
		log.Printf("DDL предупреждение (%s): %v", label, err)
	}
}

// NewPostgresStore подключается и создаёт схему (идемпотентная миграция).
func NewPostgresStore(dsn string) (*PostgresStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		return nil, err
	}
	execDDL(db, `
CREATE TABLE IF NOT EXISTS accounts (
	id          SERIAL PRIMARY KEY,
	login       TEXT UNIQUE NOT NULL,
	pass_hash   TEXT NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Роли аккаунтов (задача «роли»): 1 = игрок, 2 = ГМ. ГМ создаёт NPC/мобов
-- на карте чат-командами (запись в БД). Догоняющая миграция для старых БД.
ALTER TABLE accounts ADD COLUMN IF NOT EXISTS role INTEGER NOT NULL DEFAULT 1;
CREATE TABLE IF NOT EXISTS characters (
	id           SERIAL PRIMARY KEY,
	-- Один аккаунт может владеть несколькими персонажами: UNIQUE снят.
	account_id   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	name         TEXT UNIQUE NOT NULL,
	faction      TEXT NOT NULL,
	class_id     TEXT NOT NULL,
	armor_color  TEXT NOT NULL DEFAULT '#3a4a6b',
	level        INTEGER NOT NULL DEFAULT 1,
	xp           INTEGER NOT NULL DEFAULT 0,
	captures     INTEGER NOT NULL DEFAULT 0,
	created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	ammo         INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS settings (
	key         TEXT PRIMARY KEY,
	value       TEXT NOT NULL,
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Последняя позиция персонажа (для восстановления при входе).
ALTER TABLE characters ADD COLUMN IF NOT EXISTS pos_x   DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE characters ADD COLUMN IF NOT EXISTS pos_y   DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE characters ADD COLUMN IF NOT EXISTS pos_z   DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE characters ADD COLUMN IF NOT EXISTS pos_yaw DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE characters ADD COLUMN IF NOT EXISTS has_pos BOOLEAN NOT NULL DEFAULT false;
-- Таланты персонажа (JSON: класс -> {талант: ранг}).
ALTER TABLE characters ADD COLUMN IF NOT EXISTS talents TEXT NOT NULL DEFAULT '{}';
-- Задача «квесты в отдельную таблицу»: динамика квестов живёт ТОЛЬКО в
-- player_quests (CREATE ниже), колонка characters.quests удалена — здесь она
-- только DROP-ается (идемпотентно) для старых БД.
ALTER TABLE characters DROP COLUMN IF EXISTS quests;
-- Инвентарь персонажа (JSON: {gold, bags, equipped}) — сумки/золото в БД.
-- Догоняющая миграция для БД, созданных до этой задачи.
ALTER TABLE characters ADD COLUMN IF NOT EXISTS inventory TEXT NOT NULL DEFAULT '{}';
ALTER TABLE characters ADD COLUMN IF NOT EXISTS subfaction TEXT NOT NULL DEFAULT '';
ALTER TABLE characters ADD COLUMN IF NOT EXISTS model_path TEXT NOT NULL DEFAULT '';
-- Миграция на нескольких персонажей: снимаем UNIQUE с account_id.
-- Имя ограничения по умолчанию для account_id INTEGER UNIQUE — characters_account_id_key.
ALTER TABLE characters DROP CONSTRAINT IF EXISTS characters_account_id_key;
DROP INDEX IF EXISTS characters_account_id_key;
CREATE INDEX IF NOT EXISTS characters_account_id_idx ON characters (account_id);
`, "accounts+characters+settings")

	execDDL(db, `
-- Определения квестов: NPC-квестодатель, порядок, порог уровня и цепочка.
CREATE TABLE IF NOT EXISTS quests (
	id          TEXT PRIMARY KEY,
	npc_id      TEXT NOT NULL,
	sort_order  INTEGER NOT NULL DEFAULT 0,
	min_level   INTEGER NOT NULL DEFAULT 1,
	prev_quest  TEXT NOT NULL DEFAULT '',
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	objectives  TEXT NOT NULL DEFAULT '[]',
	rewards     TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS quests_npc_idx ON quests (npc_id, sort_order);
`, "quests")

	execDDL(db, `
-- Задача «квесты в отдельную таблицу»: определения квестов (read-only) и
-- журнал прогресса игрока (player_quests) — единственное место динамики.
CREATE TABLE IF NOT EXISTS quest_definitions (
	quest_id         TEXT PRIMARY KEY,
	name             TEXT NOT NULL,
	description     TEXT NOT NULL DEFAULT '',
	category        TEXT NOT NULL DEFAULT 'story',
	level_required   INTEGER NOT NULL DEFAULT 1,
	prerequisites   TEXT NOT NULL DEFAULT '[]',
	objectives       TEXT NOT NULL DEFAULT '[]',
	rewards          TEXT NOT NULL DEFAULT '{}',
	giver_npc_id     TEXT NOT NULL DEFAULT '',
	turnin_npc_id    TEXT NOT NULL DEFAULT '',
	repeatable       INTEGER NOT NULL DEFAULT 0,
	cooldown_seconds INTEGER NOT NULL DEFAULT 0,
	npc_id           TEXT NOT NULL DEFAULT '',
	sort_order       INTEGER NOT NULL DEFAULT 0,
	min_level        INTEGER NOT NULL DEFAULT 1,
	prev_quest       TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS player_quests (
	id              SERIAL PRIMARY KEY,
	character_id   INTEGER NOT NULL REFERENCES characters(id) ON DELETE CASCADE,
	quest_id       TEXT NOT NULL REFERENCES quest_definitions(quest_id) ON DELETE CASCADE,
	status         TEXT NOT NULL DEFAULT 'active'
		CHECK (status IN ('active','completed','turned_in','failed','abandoned')),
	progress       TEXT NOT NULL DEFAULT '{}',
	accepted_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
	completed_at   TIMESTAMPTZ,
	turned_in_at   TIMESTAMPTZ,
	repeat_count   INTEGER NOT NULL DEFAULT 0,
	UNIQUE (character_id, quest_id, repeat_count)
);
CREATE INDEX IF NOT EXISTS player_quests_char_quest_idx ON player_quests (character_id, quest_id);
CREATE INDEX IF NOT EXISTS player_quests_status_idx ON player_quests (status);
INSERT INTO quest_definitions (quest_id, name, description, category, level_required, prerequisites, objectives, rewards, giver_npc_id, turnin_npc_id, repeatable, cooldown_seconds, npc_id, sort_order, min_level, prev_quest)
SELECT q.id, q.name, q.description, 'story', q.min_level,
       CASE WHEN q.prev_quest = '' THEN '[]' ELSE '["' || q.prev_quest || '"]' END,
       q.objectives, q.rewards, q.npc_id, '', 0, 0, q.npc_id, q.sort_order, q.min_level, q.prev_quest
FROM quests q
WHERE NOT EXISTS (SELECT 1 FROM quest_definitions d WHERE d.quest_id = q.id)
ON CONFLICT (quest_id) DO NOTHING;
`, "quest_definitions+player_quests")

	execDDL(db, `
-- Данные квестодателей: ID (== quests.npc_id), имя и фраза, когда нечего
-- предложить (пустой диалог NPC). Только в БД — бутстрап записей живёт в
-- schema.sql, правки вносятся SQL-ом без пересборки сервера.
CREATE TABLE IF NOT EXISTS npcs (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL DEFAULT '',
	greeting    TEXT NOT NULL DEFAULT ''
);
-- Внешний вид NPC из БД: модель тела/головы/оружия (res://assets/models/
-- dow2/...), силуэт оружия, фракция/класс, цвет брони и масштаб. Колонки
-- добавляются идемпотентно — старые БД получают их без ручной миграции.
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS model_path  TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS head_model  TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS weapon_model TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS weapon_look TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS faction     TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS class_id    TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS armor_color TEXT NOT NULL DEFAULT '';
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS scale       REAL NOT NULL DEFAULT 1.0;
-- Положение NPC в мире (0,0,0 = использовать позицию из сцены).
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS pos_x REAL NOT NULL DEFAULT 0;
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS pos_y REAL NOT NULL DEFAULT 0;
ALTER TABLE npcs ADD COLUMN IF NOT EXISTS pos_z REAL NOT NULL DEFAULT 0;
-- Базовые записи (если строки ещё нет). Имена/приветствия не трогаем.
INSERT INTO npcs (id, name, greeting, model_path, head_model, weapon_model,
	weapon_look, faction, class_id, armor_color, scale) VALUES
	('chaplain_sm', 'КАПЕЛЛАН',
		'Возвращайся позже, солдат. Император ещё испытывает твоё терпение.',
		'res://assets/models/dow2/armor/sm_devastator_body.gltf',
		'res://assets/models/dow2/armor/sm_devastator_head.gltf',
		'res://assets/models/dow2/weapons/wpn_sm_chainsword.gltf',
		'chainsword', 'sm', 'devastator', '#2b2b2b', 1.0),
	('cursed_2', 'ДАКМАН',
		'Слова — прах. Принеси кровь и сталь, тогда поговорим.',
		'res://assets/models/dow2/armor/chaos_assault_body.gltf',
		'res://assets/models/dow2/armor/chaos_assault_head.gltf',
		'res://assets/models/dow2/weapons/wpn_chaos_chainsword.gltf',
		'chainsword', 'chaos', 'assault', '#6d2c22', 1.0)
ON CONFLICT (id) DO NOTHING;
-- Догоняющее заполнение для уже существующих квестодателей: только пока
-- model_path пуст (правки админа не перетираются).
UPDATE npcs SET model_path = 'res://assets/models/dow2/armor/sm_devastator_body.gltf',
	head_model = 'res://assets/models/dow2/armor/sm_devastator_head.gltf',
	weapon_model = 'res://assets/models/dow2/weapons/wpn_sm_chainsword.gltf',
	weapon_look = 'chainsword', faction = 'sm', class_id = 'devastator',
	armor_color = '#2b2b2b'
	WHERE id = 'chaplain_sm' AND model_path = '';
UPDATE npcs SET model_path = 'res://assets/models/dow2/armor/sm_tactical_body.gltf',
	head_model = 'res://assets/models/dow2/armor/sm_tactical_head.gltf',
	weapon_model = 'res://assets/models/dow2/weapons/wpn_sm_bolter.gltf',
	weapon_look = 'bolter', faction = 'sm', class_id = 'tactical',
	armor_color = '#b89b4d'
	WHERE id = 'commander_sm' AND model_path = '';
UPDATE npcs SET model_path = 'res://assets/models/dow2/armor/chaos_tactical_body.gltf',
	head_model = 'res://assets/models/dow2/armor/chaos_tactical_head.gltf',
	weapon_model = 'res://assets/models/dow2/weapons/wpn_chaos_bolter.gltf',
	weapon_look = 'bolter', faction = 'chaos', class_id = 'tactical',
	armor_color = '#7a1f1a'
	WHERE id = 'commander_chaos' AND model_path = '';
UPDATE npcs SET model_path = 'res://assets/models/dow2/armor/chaos_scout_body.gltf',
	head_model = 'res://assets/models/dow2/armor/sm_scout_head.gltf',
	weapon_model = 'res://assets/models/dow2/weapons/wpn_chaos_autogun.gltf',
	weapon_look = 'autogun', faction = 'chaos', class_id = 'scout',
	armor_color = '#8a3b2a'
	WHERE id = 'cursed' AND model_path = '';
UPDATE npcs SET model_path = 'res://assets/models/dow2/armor/chaos_assault_body.gltf',
	head_model = 'res://assets/models/dow2/armor/chaos_assault_head.gltf',
	weapon_model = 'res://assets/models/dow2/weapons/wpn_chaos_chainsword.gltf',
	weapon_look = 'chainsword', faction = 'chaos', class_id = 'assault',
	armor_color = '#6d2c22'
	WHERE id = 'cursed_2' AND model_path = '';
-- Предметы v2: статический справочник (item_template), экземпляры
-- (item_instance) и карта инвентаря (character_inventory).
-- Старая таблица the legacy item catalog больше не создаётся и не используется;
-- её данные переносятся миграцией server/items_migration.sql.
CREATE TABLE IF NOT EXISTS item_template (
	entry             INTEGER PRIMARY KEY,
	name              TEXT NOT NULL,
	description       TEXT,
	quality           SMALLINT NOT NULL DEFAULT 1 CHECK (quality >= 0 AND quality <= 7),
	item_level        INTEGER NOT NULL DEFAULT 1 CHECK (item_level >= 0),
	required_level    INTEGER NOT NULL DEFAULT 1 CHECK (required_level >= 0),
	item_class        INTEGER NOT NULL DEFAULT 0,
	item_subclass     INTEGER NOT NULL DEFAULT 0,
	inventory_type    INTEGER NOT NULL DEFAULT 0,
	max_stack         INTEGER NOT NULL DEFAULT 1 CHECK (max_stack > 0),
	container_slots   INTEGER NOT NULL DEFAULT 0 CHECK (container_slots >= 0),
	display_id        INTEGER,
	icon_file_data_id INTEGER,
	buy_price         BIGINT NOT NULL DEFAULT 0 CHECK (buy_price >= 0),
	sell_price        BIGINT NOT NULL DEFAULT 0 CHECK (sell_price >= 0),
	is_soulbound      BOOLEAN NOT NULL DEFAULT false,
	stats             JSONB NOT NULL DEFAULT '{}'::jsonb,
	created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Соответствие старого строкового id (slug) -> entry шаблона.
CREATE TABLE IF NOT EXISTS item_template_alias (
	slug  TEXT PRIMARY KEY,
	entry INTEGER NOT NULL REFERENCES item_template(entry) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS item_template_alias_entry_idx
	ON item_template_alias (entry);
-- Конкретный экземпляр: стак/прочность/зачарования. owner_guid = владелец.
CREATE TABLE IF NOT EXISTS item_instance (
	guid               BIGSERIAL PRIMARY KEY,
	item_entry         INTEGER NOT NULL REFERENCES item_template(entry) ON DELETE RESTRICT,
	owner_guid         BIGINT REFERENCES characters(id) ON DELETE CASCADE,
	count              INTEGER NOT NULL DEFAULT 1 CHECK (count > 0),
	durability         INTEGER NOT NULL DEFAULT 0 CHECK (durability >= 0),
	enchantments       JSONB NOT NULL DEFAULT '{}'::jsonb,
	random_property_id INTEGER NOT NULL DEFAULT 0,
	created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_item_instance_owner ON item_instance (owner_guid);
CREATE INDEX IF NOT EXISTS idx_item_instance_entry ON item_instance (item_entry);
-- Карта инвентаря. slot 0..63 — рюкзак, 100..107 — экипировка;
-- bag_guid <> NULL — предмет внутри сумки-контейнера.
CREATE TABLE IF NOT EXISTS character_inventory (
	id             BIGSERIAL PRIMARY KEY,
	character_guid BIGINT NOT NULL REFERENCES characters(id) ON DELETE CASCADE,
	bag_guid       BIGINT REFERENCES item_instance(guid) ON DELETE CASCADE,
	slot           SMALLINT NOT NULL CHECK (slot >= 0),
	item_guid      BIGINT NOT NULL REFERENCES item_instance(guid) ON DELETE CASCADE,
	created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_character_inventory_item
	ON character_inventory (item_guid);
CREATE UNIQUE INDEX IF NOT EXISTS uq_character_inventory_slot
	ON character_inventory (character_guid, COALESCE(bag_guid, 0), slot);
CREATE INDEX IF NOT EXISTS idx_character_inventory_character
	ON character_inventory (character_guid);
CREATE INDEX IF NOT EXISTS idx_character_inventory_bag
	ON character_inventory (bag_guid);
-- Валидация владения: экземпляр и сумка должны принадлежать персонажу.
CREATE OR REPLACE FUNCTION validate_character_inventory() RETURNS trigger AS $$
DECLARE
	v_item_owner BIGINT;
	v_bag_owner  BIGINT;
BEGIN
	SELECT owner_guid INTO v_item_owner FROM item_instance WHERE guid = NEW.item_guid;
	IF v_item_owner IS DISTINCT FROM NEW.character_guid THEN
		RAISE EXCEPTION 'item % does not belong to character %', NEW.item_guid, NEW.character_guid;
	END IF;
	IF NEW.bag_guid IS NOT NULL THEN
		SELECT owner_guid INTO v_bag_owner FROM item_instance WHERE guid = NEW.bag_guid;
		IF v_bag_owner IS DISTINCT FROM NEW.character_guid THEN
			RAISE EXCEPTION 'bag % does not belong to character %', NEW.bag_guid, NEW.character_guid;
		END IF;
	END IF;
	RETURN NEW;
END $$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_validate_character_inventory ON character_inventory;
CREATE TRIGGER trg_validate_character_inventory
	BEFORE INSERT OR UPDATE ON character_inventory
	FOR EACH ROW EXECUTE FUNCTION validate_character_inventory();
-- Персонажи: добавляем колонку ammo (запас патронов, вне сумки).
ALTER TABLE characters ADD COLUMN IF NOT EXISTS ammo INTEGER NOT NULL DEFAULT 0;
-- Состояние боя при выходе (HP/мана/патроны/труп) — идемпотентно для старых БД.
ALTER TABLE characters ADD COLUMN IF NOT EXISTS session_state TEXT NOT NULL DEFAULT '{}';
-- Типы монстров: статы серверного ИИ (speed/aggro/уроны), награда (xp,
-- kill_tag — тег квестовых kill-целей), респавн и внешний вид тел из
-- примитивов (color/eye_color/scale — их применяет клиент). Клиент читает
-- через GET /api/mobs; базовые типы сидит сервер (seedMobs).
CREATE TABLE IF NOT EXISTS mobs (
	id            TEXT PRIMARY KEY,
	name          TEXT NOT NULL,
	rarity        TEXT NOT NULL DEFAULT 'normal',
	model         TEXT NOT NULL DEFAULT '',       -- путь к сцене-модели (.glb/.tscn);
	                                    -- пусто или нет файла — примитивы
	wander_radius DOUBLE PRECISION NOT NULL DEFAULT 0,  -- патруль территории, м
	                                    -- (0 — стоит на точке, как раньше)
	level         INTEGER NOT NULL DEFAULT 1,  -- уровень монстра (имя + затухание опыта)
	hp            INTEGER NOT NULL DEFAULT 60,
	xp            INTEGER NOT NULL DEFAULT 25,
	kill_tag      TEXT NOT NULL DEFAULT 'chaos',
	-- Фракция моба (sm|chaos|tyranid): свои не агрятся, чужие — цели ИИ.
	faction       TEXT NOT NULL DEFAULT '',
	speed         DOUBLE PRECISION NOT NULL DEFAULT 3.2,
	aggro         DOUBLE PRECISION NOT NULL DEFAULT 25,
	melee_range   DOUBLE PRECISION NOT NULL DEFAULT 2.2,
	melee_damage  DOUBLE PRECISION NOT NULL DEFAULT 15,
	ranged_range  DOUBLE PRECISION NOT NULL DEFAULT 14,
	ranged_damage DOUBLE PRECISION NOT NULL DEFAULT 8,
	attack_cd     DOUBLE PRECISION NOT NULL DEFAULT 1.6,
	respawn_sec   INTEGER NOT NULL DEFAULT 25,
	color         TEXT NOT NULL DEFAULT '#401414',
	eye_color     TEXT NOT NULL DEFAULT '#ff4026',
	scale         DOUBLE PRECISION NOT NULL DEFAULT 1.0,
	yells         TEXT NOT NULL DEFAULT '[]',   -- фразы моба (JSON-массив криков)
	yell_death    TEXT NOT NULL DEFAULT '',     -- прощальный крик при гибели
	yell_escaped  TEXT NOT NULL DEFAULT ''      -- прощальный крик при побеге
);
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS faction TEXT NOT NULL DEFAULT '';
-- Старые строки (в т.ч. засеянные до появления фракций) не перезаписываются
-- сидом (ON CONFLICT DO NOTHING) — доводим их до актуальных значений.
UPDATE mobs SET faction = 'tyranid' WHERE faction = '' AND id IN
	('eretic', 'imperial_guard', 'termagant', 'zoanthrope',
	 'cultist', 'rare_beast', 'world_boss');
UPDATE mobs SET faction = 'sm' WHERE faction = '' AND id = 'imperial_infantry';
UPDATE mobs SET faction = 'chaos' WHERE faction = '' AND id = 'chaos_infantry';
UPDATE mobs SET model = 'res://assets/models/dow/all_models/w40k/common/units/imperial_guard_guardsman.glb'
	WHERE id = 'imperial_infantry' AND model <> 'res://assets/models/dow/all_models/w40k/common/units/imperial_guard_guardsman.glb';
-- Точки спавна монстров: id инстанса (стабильный ID у клиентов) + тип +
-- позиция. «Новый монстр у всех» = INSERT в mobs + INSERT в mob_spawns:
-- сервер перечитывает обе таблицы каждые 30 секунд (без рестарта).
CREATE TABLE IF NOT EXISTS mob_spawns (
	id     TEXT PRIMARY KEY,
	mob_id TEXT NOT NULL,
	x      DOUBLE PRECISION NOT NULL DEFAULT 0,
	y      DOUBLE PRECISION NOT NULL DEFAULT 0,
	z      DOUBLE PRECISION NOT NULL DEFAULT 0,
	respawn_chance DOUBLE PRECISION NOT NULL DEFAULT 1.0
);
-- Препятствия мира для серверного навмеша (боксовые укрытия; см. navmesh.go).
CREATE TABLE IF NOT EXISTS world_obstacles (
	id    TEXT PRIMARY KEY,
	x     DOUBLE PRECISION NOT NULL DEFAULT 0,
	z     DOUBLE PRECISION NOT NULL DEFAULT 0,
	yaw   DOUBLE PRECISION NOT NULL DEFAULT 0,
	sx    DOUBLE PRECISION NOT NULL DEFAULT 1,
	sz    DOUBLE PRECISION NOT NULL DEFAULT 1,
	min_y DOUBLE PRECISION NOT NULL DEFAULT 0,
	max_y DOUBLE PRECISION NOT NULL DEFAULT 3
);
`, "npcs+item_template+mobs+mob_spawns+world_obstacles")

	execDDL(db, `
-- Догоняющие миграции для БД, созданных до появления редких монстров.
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS rarity TEXT NOT NULL DEFAULT 'normal';
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS model TEXT NOT NULL DEFAULT '';
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS wander_radius DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS level INTEGER NOT NULL DEFAULT 1;
ALTER TABLE mob_spawns ADD COLUMN IF NOT EXISTS respawn_chance DOUBLE PRECISION NOT NULL DEFAULT 1.0;
-- Фразы/крики мобов (задача «тексты мобов только в БД»): колонки есть не у всех
-- старых БД — догоняющая миграция. Данные ниже: сид world_boss, но ТОЛЬКО если
-- админ ещё не заполнял тексты (пустые дефолты) — правки игрока не перетираются.
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS yells TEXT NOT NULL DEFAULT '[]';
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS yell_death TEXT NOT NULL DEFAULT '';
ALTER TABLE mobs ADD COLUMN IF NOT EXISTS yell_escaped TEXT NOT NULL DEFAULT '';
UPDATE mobs SET
	yells = '["СМЕРТНЫЙ РОЙ ГЛОТАЕТ ЭТОТ МИР — КАЖДЫЙ ВАШ ВДОХ ПОСЛЕДНИЙ!", "ВАША ИМПЕРИЯ УЖЕ ТРУП. МЫ ЛИШЬ ДОЕДАЕМ КОСТИ!", "КТО-ТО ОСМЕЛИТСЯ СТОЯТЬ ПЕРЕДО МНОЙ? ВЫПРЯМИСЬ И УМРИ!", "ГЕНЕСЕАЛ ВЪЕДАЕТСЯ В КАЖДЫЙ ТВОЙ ВДОХ. СКОРО ТЫ СТАНЕШЬ ОДНИМ ИЗ НАС!", "НЕ БЕГИ, ЧЕЛОВЕК. БЕГ ТОЛЬКО ЗАСТАВИТ МЕНЯ СМЕЯТЬСЯ.", "ХОРДА ГОЛОДНА. ВАША ПЛОТЬ — ПЕРВОЕ ПОДНОШЕНИЕ!"]',
    yell_death = 'ХР-Р-Р... ТЫ... УБИЛ МЕНЯ?..',
    yell_escaped = 'МЫ ВЕРНЁМСЯ... ХОРДА ВСЕГДА ВЕРНЁТСЯ...'
WHERE id = 'world_boss' AND yells = '[]' AND yell_death = '' AND yell_escaped = '';
`, "mobs+migrations")

	execDDL(db, `
-- Уровни сидовых мобов для БД, где колонка только что добавлена (level=1 —
-- дефолт миграции). Правки админов выше 1 не трогаем.
UPDATE mobs SET level = 3  WHERE id IN ('eretic', 'termagant') AND level = 1;
UPDATE mobs SET level = 5  WHERE id = 'cultist'    AND level = 1;
UPDATE mobs SET level = 10 WHERE id = 'rare_beast' AND level = 1;
UPDATE mobs SET level = 20 WHERE id = 'world_boss' AND level = 1;
UPDATE mobs SET level = 6  WHERE id IN ('imperial_guard', 'zoanthrope') AND level = 1;
-- Статы мобов в БД — ИТОГОВЫЕ: сервер больше не масштабирует hp/урон/XP
-- по уровню (level остаётся для имени над головой и затухания опыта у
-- high-level игроков). Догоняющая миграция для БД, где после прежней схемы
-- scaledMob остались БАЗОВЫЕ статы уровня 1: приводим их к итоговым.
-- Guard по точным старым значениям — правки админов не трогаем; после
-- первого применения строки уже не совпадают (идемпотентно). Свежая БД
-- получает эти же значения из defaultMobs.
UPDATE mobs SET hp = 58, xp = 25, ranged_damage = 13.15, respawn_sec = 30
 WHERE id IN ('eretic', 'termagant') AND hp = 38 AND ranged_damage = 6.15
   AND xp IN (19, 25);
UPDATE mobs SET xp = 21, ranged_damage = 10, respawn_sec = 30
 WHERE id = 'cultist' AND hp = 41 AND ranged_damage = 5
   AND xp IN (16, 21);
UPDATE mobs SET hp = 195, xp = 60, melee_damage = 15.64, respawn_sec = 1000
 WHERE id = 'rare_beast' AND hp = 95 AND melee_damage = 10.64
   AND xp IN (64, 84);
UPDATE mobs SET hp = 3654, xp = 70, melee_damage = 40.58, ranged_damage = 14.75, respawn_sec = 3600
 WHERE id = 'world_boss' AND hp = 448 AND melee_damage = 15.58
   AND xp IN (649, 845);
UPDATE mobs SET hp = 73, xp = 29, ranged_damage = 13.5, respawn_sec = 30
 WHERE id IN ('imperial_guard', 'zoanthrope') AND hp = 52 AND ranged_damage = 6.5
   AND xp IN (22, 29);
`, "mobs+stats")

	execDDL(db, `
-- Награды квестов: квестовый опыт снижен примерно на 30%, чтобы убийства
-- и исследования не были лишь фоном. Guard — только старые значения XP;
-- золото, предметы и админские правки сохраняются.
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '140'::jsonb)::text
 WHERE id = 'q_perimeter_sm' AND (rewards::jsonb->>'xp')::int = 200;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '210'::jsonb)::text
 WHERE id = 'q_trophies_sm' AND (rewards::jsonb->>'xp')::int = 300;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '560'::jsonb)::text
 WHERE id = 'q_veteran_sm' AND (rewards::jsonb->>'xp')::int = 800;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '140'::jsonb)::text
 WHERE id = 'q_perimeter_chaos' AND (rewards::jsonb->>'xp')::int = 200;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '210'::jsonb)::text
 WHERE id = 'q_trophies_chaos' AND (rewards::jsonb->>'xp')::int = 300;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '560'::jsonb)::text
 WHERE id = 'q_veteran_chaos' AND (rewards::jsonb->>'xp')::int = 800;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '1050'::jsonb)::text
 WHERE id = 'q_ritual_chaos' AND (rewards::jsonb->>'xp')::int = 1500;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '2100'::jsonb)::text
 WHERE id = 'q_legion_chaos' AND (rewards::jsonb->>'xp')::int = 3000;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '840'::jsonb)::text
 WHERE id IN ('q_forgegate_sm', 'q_forgegate_chaos')
   AND (rewards::jsonb->>'xp')::int = 1200;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '630'::jsonb)::text
 WHERE id = 'q_gorn_01' AND (rewards::jsonb->>'xp')::int = 900;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '910'::jsonb)::text
 WHERE id = 'q_gorn_02' AND (rewards::jsonb->>'xp')::int = 1300;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '1260'::jsonb)::text
 WHERE id = 'q_gorn_03' AND (rewards::jsonb->>'xp')::int = 1800;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '1680'::jsonb)::text
 WHERE id = 'q_gorn_04' AND (rewards::jsonb->>'xp')::int = 2400;
UPDATE quests SET rewards = jsonb_set(rewards::jsonb, '{xp}', '2240'::jsonb)::text
 WHERE id = 'q_gorn_05' AND (rewards::jsonb->>'xp')::int = 3200;
`, "quests+rewards")

	execDDL(db, `
-- Площадки мировых ивентов (WoW-стиль): ФИКСИРОВАННЫЕ записи о том, ГДЕ
-- происходят ивенты («Ритуал культистов», мир-босс). Сервер подтягивает их
-- сам (раз в 30 сек) и пишет состояние старта/финиша ОБНОВЛЕНИЕМ этой же
-- строки — новых записей не накапливается (без спама); новая площадка =
-- один INSERT. kind: 'ritual' | 'boss'; interval_sec — кулдаун после финиша.
CREATE TABLE IF NOT EXISTS event_sites (
	id            TEXT PRIMARY KEY,
	kind          TEXT NOT NULL DEFAULT 'ritual',
	name          TEXT NOT NULL,
	pos_x         DOUBLE PRECISION NOT NULL DEFAULT 0,
	pos_z         DOUBLE PRECISION NOT NULL DEFAULT 0,
	radius        DOUBLE PRECISION NOT NULL DEFAULT 12,   -- круг обряда (boss: 0)
	interval_sec  DOUBLE PRECISION NOT NULL DEFAULT 180,  -- кулдаун, сек
	enabled       BOOLEAN NOT NULL DEFAULT true,
	status        TEXT NOT NULL DEFAULT 'idle',           -- idle | active
	started_at    TIMESTAMPTZ,
	finished_at   TIMESTAMPTZ,
	last_result   TEXT NOT NULL DEFAULT '',
	owner         TEXT NOT NULL DEFAULT ''                 -- кто взял точку (capture): '' | sm | chaos
);
-- Точка захвата (kind='capture') — обычная строка event_sites: координаты,
-- радиус и колонка owner (кто взял). Владелец пишется при захвате и
-- переживает рестарт сервера.
ALTER TABLE event_sites ADD COLUMN IF NOT EXISTS owner TEXT NOT NULL DEFAULT '';
-- Мировые ивенты: время начала (started_at) и завершения (finished_at).
-- (УСТАРЕЛО: журнал запусков больше не ведётся — состояние ивента живёт
-- в event_sites; таблица оставлена для существующих данных.)
CREATE TABLE IF NOT EXISTS events (
	id          SERIAL PRIMARY KEY,
	type        TEXT NOT NULL DEFAULT 'ritual',
	status      TEXT NOT NULL DEFAULT 'active',
	site        TEXT NOT NULL DEFAULT '',
	pos_x       DOUBLE PRECISION NOT NULL DEFAULT 0,
	pos_z       DOUBLE PRECISION NOT NULL DEFAULT 0,
	radius      DOUBLE PRECISION NOT NULL DEFAULT 12,
	progress    DOUBLE PRECISION NOT NULL DEFAULT 0,
	result      TEXT NOT NULL DEFAULT '',
	started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS events_started_at_idx ON events (started_at DESC);
`, "events")
	// 3D-модели предметов, созданных до появления колонки model_path: без
	// этого надетые вещи не отображаются на персонаже. Заполняются только
	// пустые значения — правки админа не перетираются.
	return &PostgresStore{db: db}, nil
}

func (s *PostgresStore) CreateAccount(login, passHash string) (int64, error) {
	var id int64
	err := s.db.QueryRow(
		`INSERT INTO accounts (login, pass_hash) VALUES ($1, $2) RETURNING id`,
		login, passHash).Scan(&id)
	if err != nil {
		// 23505 = unique_violation в PostgreSQL.
		if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
			return 0, ErrExists
		}
		return 0, err
	}
	return id, nil
}

func (s *PostgresStore) GetAccountByLogin(login string) (int64, string, int, error) {
	var id int64
	var passHash string
	var role int
	err := s.db.QueryRow(
		`SELECT id, pass_hash, role FROM accounts WHERE login = $1`, login).
		Scan(&id, &passHash, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", 0, ErrNotFound
	}
	if role == 0 {
		role = 1 // старые строки без роли — игрок
	}
	return id, passHash, role, err
}

const characterColumns = `id, account_id, name, faction, class_id, armor_color, level, xp, captures,
		       pos_x, pos_y, pos_z, pos_yaw, has_pos, talents, inventory, ammo, subfaction, model_path,
		       session_state`

func scanCharacter(row interface{ Scan(...any) error }) (*Character, error) {
	c := &Character{}
	err := row.Scan(&c.ID, &c.AccountID, &c.Name, &c.Faction, &c.ClassID, &c.ArmorColor,
		&c.Level, &c.XP, &c.Captures,
		&c.PosX, &c.PosY, &c.PosZ, &c.PosYaw, &c.HasPos, &c.Talents, &c.Inventory,
		&c.Ammo, &c.SubFaction, &c.ModelPath, &c.SessionState)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if c.Talents == "" {
		c.Talents = "{}"
	}
	if c.Inventory == "" {
		c.Inventory = "{}"
	}
	if c.SessionState == "" {
		c.SessionState = "{}"
	}
	return c, nil
}

// GetCharacter — персонаж по стабильному ID (не по аккаунту).
func (s *PostgresStore) GetCharacter(charID int64) (*Character, error) {
	return scanCharacter(s.db.QueryRow(
		`SELECT `+characterColumns+` FROM characters WHERE id = $1`, charID))
}

// ListCharacters — все персонажи аккаунта (экран выбора после логина).
func (s *PostgresStore) ListCharacters(accountID int64) ([]*Character, error) {
	rows, err := s.db.Query(
		`SELECT `+characterColumns+` FROM characters WHERE account_id = $1 ORDER BY id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Character{}
	for rows.Next() {
		c, err := scanCharacter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateCharacter(c *Character) error {
	talents := c.Talents
	if talents == "" {
		talents = "{}"
	}
	inventory := c.Inventory
	if inventory == "" {
		inventory = "{}"
	}
	ammo := c.Ammo
	err := s.db.QueryRow(`
		INSERT INTO characters (account_id, name, faction, class_id, armor_color, level, xp, captures, talents, inventory, ammo, subfaction, model_path)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id`,
		c.AccountID, c.Name, c.Faction, c.ClassID, c.ArmorColor,
		c.Level, c.XP, c.Captures, talents, inventory, ammo, c.SubFaction, c.ModelPath).
		Scan(&c.ID)
	if err != nil {
		if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
			return ErrExists
		}
		return err
	}
	return nil
}

func (s *PostgresStore) SaveProgression(charID int64, level, xp, captures int, classID string) error {
	res, err := s.db.Exec(`
		UPDATE characters SET level=$2, xp=$3, captures=$4, class_id=$5
		WHERE id=$1`, charID, level, xp, captures, classID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SavePosition(charID int64, x, y, z, yaw float64) error {
	res, err := s.db.Exec(`
		UPDATE characters SET pos_x=$2, pos_y=$3, pos_z=$4, pos_yaw=$5, has_pos=true
		WHERE id=$1`, charID, x, y, z, yaw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SaveSessionState(charID int64, state string) error {
	if state == "" {
		state = "{}"
	}
	res, err := s.db.Exec(`
		UPDATE characters SET session_state=$2 WHERE id=$1`, charID, state)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SaveTalents(charID int64, talents string) error {
	if talents == "" {
		talents = "{}"
	}
	res, err := s.db.Exec(`
		UPDATE characters SET talents=$2 WHERE id=$1`, charID, talents)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// questDefExists — есть ли определение квеста в quest_definitions.
func (s *PostgresStore) questDefExists(qid string) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM quest_definitions WHERE quest_id = $1`, qid).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// SaveQuestState — состояние квестов персонажа в таблицу player_quests
// (журнал прогресса игрока, WoW-стиль: статусы, прогресс, repeat_count).
// Таблица quest_definitions — read-only определения квестов (FK сущности).
func (s *PostgresStore) SaveQuestState(charID int64, state string) error {
	if state == "" {
		state = "{}"
	}
	var parsed struct {
		Active map[string][]int `json:"active"`
		Done   []string         `json:"done"`
	}
	if err := json.Unmarshal([]byte(state), &parsed); err != nil {
		return err
	}
	now := time.Now()
	for qid, prog := range parsed.Active {
		if len(qid) > 100 {
			return nil // некорректный ID — отбрасываем на уровне обработчика
		}
		ok, err2 := s.questDefExists(qid)
		if err2 != nil {
			return err2
		}
		if !ok {
			continue // нет определения квеста — не сохраняем состояние
		}
		progress := map[string]int{}
		for i, v := range prog {
			progress[fmt.Sprintf("%d", i)] = v
		}
		pj, err := json.Marshal(progress)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(`
			INSERT INTO player_quests (character_id, quest_id, status, progress, accepted_at, completed_at, turned_in_at, repeat_count)
			VALUES ($1, $2, 'active', $3, $4, NULL, NULL, 0)
			ON CONFLICT (character_id, quest_id, repeat_count) DO UPDATE
				SET status = 'active', progress = $3, accepted_at = $4, completed_at = NULL, turned_in_at = NULL`,
			charID, qid, string(pj), now); err != nil {
			return err
		}
	}
	// for _, qid := range parsed.Done {
	// 	if len(qid) > 100 {
	// 		continue
	// 	}
	// 	ok, err2 := s.questDefExists(qid)
	// 	if err2 != nil {
	// 		return err2
	// 	}
	// 	if !ok {
	// 		continue // нет определения квеста — не сохраняем состояние
	// 	}
	// 	if _, err := s.db.Exec(`
	// 		INSERT INTO player_quests (character_id, quest_id, status, progress, accepted_at, completed_at, turned_in_at, repeat_count)
	// 		VALUES ($1, $2, 'turned_in', '{}', $4, $5, $6, 1)
	// 		ON CONFLICT (character_id, quest_id, repeat_count) DO UPDATE
	// 			SET status = 'turned_in', progress = '{}', accepted_at = $4, completed_at = $5, turned_in_at = $6`,
	// 		charID, qid, now, now, now); err != nil {
	// 		return err
	// 	}
	// }
	for _, qid := range parsed.Done {
		if len(qid) > 100 {
			continue
		}
		ok, err2 := s.questDefExists(qid)
		if err2 != nil {
			return err2
		}
		if !ok {
			continue
		}
		// Сначала помечаем существующую активную строку (repeat_count=0)
		// как сданную — без создания дубля.
		res, err := s.db.Exec(`
		UPDATE player_quests
		SET status = 'turned_in',
			progress = '{}',
			completed_at = $3,
			turned_in_at = $3
		WHERE character_id = $1 AND quest_id = $2 AND status = 'active'`,
			charID, qid, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// Активной строки не было (например, сдача после перезапуска
			// или GM-пометка) — вставляем turned_in с repeat_count=1.
			// Параметры пронумерованы последовательно ($1..$3), без пропусков.
			if _, err := s.db.Exec(`
			INSERT INTO player_quests (character_id, quest_id, status, progress, accepted_at, completed_at, turned_in_at, repeat_count)
			VALUES ($1, $2, 'turned_in', '{}', $3, $3, $3, 1)
			ON CONFLICT (character_id, quest_id, repeat_count) DO UPDATE
				SET status = 'turned_in',
					progress = '{}',
					completed_at = $3,
					turned_in_at = $3`,
				charID, qid, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// GetQuestState — читает состояние квестов персонажа из player_quests
// (JSON: {active:{id:[прогресс]}, done:[id]}). done = квесты со status
// 'turned_in'; active = записи со status 'active'.
func (s *PostgresStore) GetQuestState(charID int64) (string, error) {
	rows, err := s.db.Query(`
		SELECT quest_id, status, progress FROM player_quests
		WHERE character_id = $1 AND status IN ('active','turned_in')`, charID)
	if err != nil {
		return "", err
	}
	type entry struct {
		questID  string
		status   string
		progress string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.questID, &e.status, &e.progress); err != nil {
			rows.Close()
			return "", err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()

	active := map[string]any{}
	done := []string{}
	for _, e := range entries {
		switch e.status {
		case "active":
			var prog map[string]int
			if e.progress != "" && e.progress != "{}" {
				if err := json.Unmarshal([]byte(e.progress), &prog); err != nil {
					return "", err
				}
			}
			type kv struct {
				i int
				v int
			}
			var kvs []kv
			maxIdx := -1
			for k, v := range prog {
				var i int
				if _, err := fmt.Sscanf(k, "%d", &i); err != nil {
					return "", err
				}
				kvs = append(kvs, kv{i, v})
				if i > maxIdx {
					maxIdx = i
				}
			}
			arr := make([]int, maxIdx+1)
			for _, x := range kvs {
				arr[x.i] = x.v
			}
			active[e.questID] = arr
		case "turned_in":
			done = append(done, e.questID)
		}
	}
	out, err := json.Marshal(map[string]any{"active": active, "done": done})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Quests — все определения квестов в порядке (npc_id, sort_order).
func (s *PostgresStore) Quests() ([]Quest, error) {
	rows, err := s.db.Query(`
		SELECT id, npc_id, sort_order, min_level, prev_quest, name, description,
		       objectives, rewards
		FROM quests ORDER BY npc_id, sort_order, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Quest{}
	for rows.Next() {
		var q Quest
		if err := rows.Scan(&q.ID, &q.NPCID, &q.SortOrder, &q.MinLevel,
			&q.PrevQuest, &q.Name, &q.Description, &q.Objectives, &q.Rewards); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// CreateQuest — новое определение квеста (ErrExists при дубле ID).
func (s *PostgresStore) CreateQuest(q *Quest) error {
	res, err := s.db.Exec(`
		INSERT INTO quests (id, npc_id, sort_order, min_level, prev_quest, name, description, objectives, rewards)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO NOTHING`,
		q.ID, q.NPCID, q.SortOrder, q.MinLevel, q.PrevQuest,
		q.Name, q.Description, q.Objectives, q.Rewards)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrExists
	}
	return nil
}

// NPCs — все записи квестодателей (таблица npcs).
func (s *PostgresStore) NPCs() ([]NPC, error) {
	rows, err := s.db.Query(`
		SELECT id, name, greeting, model_path, head_model, weapon_model,
			weapon_look, faction, class_id, armor_color, scale,
			pos_x, pos_y, pos_z
		FROM npcs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NPC{}
	for rows.Next() {
		var n NPC
		if err := rows.Scan(&n.ID, &n.Name, &n.Greeting, &n.ModelPath,
			&n.HeadModel, &n.WeaponModel, &n.WeaponLook, &n.Faction,
			&n.ClassID, &n.ArmorColor, &n.Scale,
			&n.PosX, &n.PosY, &n.PosZ); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CreateNPC — новая запись квестодателя (ErrExists при дубле ID).
// Незаполненные поля внешности получают безопасные значения по умолчанию.
func (s *PostgresStore) CreateNPC(n *NPC) error {
	if n.Faction == "" {
		n.Faction = "sm"
	}
	if n.ClassID == "" {
		n.ClassID = "tactical"
	}
	if n.WeaponLook == "" {
		n.WeaponLook = "bolter"
	}
	if n.Scale <= 0 {
		n.Scale = 1.0
	}
	res, err := s.db.Exec(`
		INSERT INTO npcs (id, name, greeting, model_path, head_model,
			weapon_model, weapon_look, faction, class_id, armor_color, scale)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING`, n.ID, n.Name, n.Greeting, n.ModelPath,
		n.HeadModel, n.WeaponModel, n.WeaponLook, n.Faction, n.ClassID,
		n.ArmorColor, n.Scale)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrExists
	}
	return nil
}

// UpdateNPCPosition — сохранить положение NPC (ГМ-инструмент).
func (s *PostgresStore) UpdateNPCPosition(id string, x, y, z float64) error {
	res, err := s.db.Exec(`UPDATE npcs SET pos_x=$1, pos_y=$2, pos_z=$3 WHERE id=$4`,
		x, y, z, id)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrNotFound
	}
	return nil
}

// Items — все определения предметов (item_template) в форме старого API.
func (s *PostgresStore) Items() ([]Item, error) {
	templates, err := s.ItemTemplates()
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(templates))
	for i := range templates {
		out = append(out, templates[i].ToItem())
	}
	return out, nil
}

// MobLoot — правила дропа с монстров. Колонки reference_id/drop_scope
// появляются после полной миграции; до неё читаем базовый набор и подставляем
// значения по умолчанию (вложенные пулы тогда берутся из встроенного конфига).
func (s *PostgresStore) MobLoot() ([]MobLoot, error) {
	refExpr, scopeExpr := "0", "'per_player'"
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'mob_loot' AND column_name = 'reference_id'`).Scan(&n); err == nil && n > 0 {
		refExpr = "COALESCE(reference_id, 0)"
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'mob_loot' AND column_name = 'drop_scope'`).Scan(&n); err == nil && n > 0 {
		scopeExpr = "COALESCE(drop_scope, 'per_player')"
	}
	q := `SELECT id, mob_id, COALESCE(item_entry, 0), chance, group_id,
	       min_count, max_count, COALESCE(quest_id, ''), max_owned,
	       ` + refExpr + `, ` + scopeExpr + `, COALESCE(comment, '')
	       FROM mob_loot ORDER BY mob_id, group_id, id`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MobLoot
	for rows.Next() {
		var r MobLoot
		if err := rows.Scan(&r.ID, &r.MobID, &r.ItemEntry, &r.Chance, &r.GroupID,
			&r.MinCount, &r.MaxCount, &r.QuestID, &r.MaxOwned, &r.ReferenceID,
			&r.DropScope, &r.Comment); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReferenceLoot — вложенные пулы дропа; при отсутствии таблицы — ошибка.
func (s *PostgresStore) ReferenceLoot() ([]ReferenceLoot, error) {
	rows, err := s.db.Query(`
		SELECT id, name, item_entry, chance, group_id, min_count, max_count,
		       COALESCE(quest_id, ''), max_owned, COALESCE(comment, '')
		FROM reference_loot ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReferenceLoot
	for rows.Next() {
		var r ReferenceLoot
		if err := rows.Scan(&r.ID, &r.Name, &r.ItemEntry, &r.Chance, &r.GroupID,
			&r.MinCount, &r.MaxCount, &r.QuestID, &r.MaxOwned, &r.Comment); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// boolToInt converts bool to 0/1 for SQL compatibility.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Mobs — все типы монстров в порядке id.
func (s *PostgresStore) Mobs() ([]Mob, error) {
	rows, err := s.db.Query(`
		SELECT id, name, rarity, model, wander_radius, level, hp, xp, kill_tag, faction, speed, aggro, melee_range, melee_damage,
		       ranged_range, ranged_damage, attack_cd, respawn_sec, color, eye_color, scale,
		       yells, yell_death, yell_escaped
		FROM mobs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Mob{}
	for rows.Next() {
		var m Mob
		var yellsRaw string
		if err := rows.Scan(&m.ID, &m.Name, &m.Rarity, &m.Model, &m.WanderRadius, &m.Level, &m.HP, &m.XP, &m.KillTag, &m.Faction, &m.Speed, &m.Aggro,
			&m.MeleeRange, &m.MeleeDamage, &m.RangedRange, &m.RangedDamage,
			&m.AttackCD, &m.RespawnSec, &m.Color, &m.EyeColor, &m.Scale,
			&yellsRaw, &m.YellDeath, &m.YellEscaped); err != nil {
			return nil, err
		}
		// Фразы — JSON-массив в TEXT-колонке; мусор/пустота — пустой список.
		if yellsRaw != "" && yellsRaw != "[]" {
			_ = json.Unmarshal([]byte(yellsRaw), &m.Yells)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CreateMob — новый тип монстра (ErrExists при дубле ID).
func (s *PostgresStore) CreateMob(m *Mob) error {
	yellsRaw := "[]"
	if len(m.Yells) > 0 {
		if b, err := json.Marshal(m.Yells); err == nil {
			yellsRaw = string(b)
		}
	}
	res, err := s.db.Exec(`
		INSERT INTO mobs (id, name, rarity, model, wander_radius, level, hp, xp, kill_tag, faction, speed, aggro, melee_range, melee_damage,
		                  ranged_range, ranged_damage, attack_cd, respawn_sec, color, eye_color, scale,
		                  yells, yell_death, yell_escaped)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
		ON CONFLICT (id) DO NOTHING`,
		m.ID, m.Name, m.Rarity, m.Model, m.WanderRadius, m.Level, m.HP, m.XP, m.KillTag, m.Faction, m.Speed, m.Aggro, m.MeleeRange, m.MeleeDamage,
		m.RangedRange, m.RangedDamage, m.AttackCD, m.RespawnSec, m.Color, m.EyeColor, m.Scale,
		yellsRaw, m.YellDeath, m.YellEscaped)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrExists
	}
	return nil
}

// MobSpawns — точки спавна в порядке id.
func (s *PostgresStore) MobSpawns() ([]MobSpawn, error) {
	rows, err := s.db.Query(`SELECT id, mob_id, x, y, z, respawn_chance FROM mob_spawns ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MobSpawn{}
	for rows.Next() {
		var s2 MobSpawn
		if err := rows.Scan(&s2.ID, &s2.MobID, &s2.X, &s2.Y, &s2.Z, &s2.RespawnChance); err != nil {
			return nil, err
		}
		out = append(out, s2)
	}
	return out, rows.Err()
}

// CreateMobSpawn — новая точка спавна (ErrExists при дубле ID).
func (s *PostgresStore) CreateMobSpawn(sp *MobSpawn) error {
	res, err := s.db.Exec(`
		INSERT INTO mob_spawns (id, mob_id, x, y, z, respawn_chance) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO NOTHING`, sp.ID, sp.MobID, sp.X, sp.Y, sp.Z, sp.RespawnChance)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrExists
	}
	return nil
}

// DeleteMobSpawn — убрать точку спавна (ГМ-команда .npc del). Возвращает
// ErrNotFound, если точки не было (reloadDefs уберёт врага по исчезновению
// строки из кэша — см. main.go).
func (s *PostgresStore) DeleteMobSpawn(id string) error {
	res, err := s.db.Exec(`DELETE FROM mob_spawns WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrNotFound
	}
	return nil
}

// Obstacles — препятствия мира (world_obstacles) для навмеша, по id.
func (s *PostgresStore) Obstacles() ([]NavObstacle, error) {
	rows, err := s.db.Query(`SELECT id, x, z, yaw, sx, sz, min_y, max_y FROM world_obstacles ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NavObstacle{}
	for rows.Next() {
		var o NavObstacle
		if err := rows.Scan(&o.ID, &o.X, &o.Z, &o.Yaw, &o.SX, &o.SZ, &o.MinY, &o.MaxY); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CreateObstacle — новое препятствие (ErrExists при дубле ID; сид укрытий).
func (s *PostgresStore) CreateObstacle(o *NavObstacle) error {
	res, err := s.db.Exec(`
		INSERT INTO world_obstacles (id, x, z, yaw, sx, sz, min_y, max_y) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (id) DO NOTHING`,
		o.ID, o.X, o.Z, o.Yaw, o.SX, o.SZ, o.MinY, o.MaxY)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return ErrExists
	}
	return nil
}

func (s *PostgresStore) Close() error { return s.db.Close() }

func (s *PostgresStore) GetSettings() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetSetting(key, value string) error {
	_, err := s.db.Exec(`
		INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		key, value)
	return err
}

// CreateEventSite — новая площадка ивента (идемпотентный сид по ID).
func (s *PostgresStore) CreateEventSite(site *EventSite) error {
	res, err := s.db.Exec(`
		INSERT INTO event_sites (id, kind, name, pos_x, pos_z, radius, interval_sec, enabled)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO NOTHING`,
		site.ID, site.Kind, site.Name, site.X, site.Z, site.Radius,
		site.IntervalSec, site.Enabled)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrExists
	}
	return nil
}

// EventSites — все площадки ивентов (расписание, восстановление, REST).
func (s *PostgresStore) EventSites() ([]EventSite, error) {
	rows, err := s.db.Query(`
		SELECT id, kind, name, pos_x, pos_z, radius, interval_sec, enabled,
		       status, started_at, finished_at, last_result, owner
		FROM event_sites ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventSite{}
	for rows.Next() {
		var site EventSite
		var started, finished sql.NullTime
		if err := rows.Scan(&site.ID, &site.Kind, &site.Name, &site.X, &site.Z,
			&site.Radius, &site.IntervalSec, &site.Enabled, &site.Status,
			&started, &finished, &site.LastResult, &site.Owner); err != nil {
			return nil, err
		}
		if started.Valid {
			t := started.Time
			site.StartedAt = &t
		}
		if finished.Valid {
			t := finished.Time
			site.FinishedAt = &t
		}
		out = append(out, site)
	}
	return out, rows.Err()
}

// SaveEventSiteOwner — записать владельца точки захвата (event_sites.owner):
// "" — нейтрально, "sm" | "chaos" — фракция-владелец.
func (s *PostgresStore) SaveEventSiteOwner(siteID, owner string) error {
	_, err := s.db.Exec(`
		UPDATE event_sites SET owner = $2 WHERE id = $1`, siteID, owner)
	return err
}

// SaveEventSiteState — обновить состояние площадки одной строкой (без INSERT):
// старт — status=active, started_at=at, finished_at очищается; иначе — финиш,
// finished_at=at, last_result=result.
func (s *PostgresStore) SaveEventSiteState(siteID, status string, at time.Time,
	result string) error {
	if status == "active" {
		_, err := s.db.Exec(`
			UPDATE event_sites
			SET status = 'active', started_at = $2, finished_at = NULL, last_result = ''
			WHERE id = $1`, siteID, at)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE event_sites
		SET status = 'idle', finished_at = $2, last_result = $3
		WHERE id = $1`, siteID, at, result)
	return err
}

// --- JSON-файловое хранилище (dev fallback) ----------------------------------

// JSONStore — персистентность в один JSON-файл. Для разработки без PostgreSQL.
type JSONStore struct {
	mu                sync.Mutex
	path              string
	Accounts          []jsonAccount     `json:"accounts"`
	Characters        []jsonCharacter   `json:"characters"`
	Settings          map[string]string `json:"settings"`                 // игровые настройки (ключ -> значение)
	Events            []GameEvent       `json:"events"`                   // мировые ивенты (хранятся последние 200)
	QuestRows         []Quest           `json:"quests"`                   // определения квестов (см. Quests())
	NPCRows           []NPC             `json:"npcs"`                     // данные квестодателей (см. NPCs())
	ItemRows          []Item            `json:"items,omitempty"`          // legacy-кэш (мигрируется в TemplateRows)
	TemplateRows      []ItemTemplate    `json:"item_templates"`           // справочник (item_template)
	NextInstanceID    int64             `json:"next_instance_id"`         // synthetic item_instance.guid
	MobRows           []Mob             `json:"mobs"`                     // типы монстров (см. Mobs())
	MobSpawnRows      []MobSpawn        `json:"mob_spawns"`               // точки спавна (см. MobSpawns())
	LootRows          []MobLoot         `json:"mob_loot,omitempty"`       // правила дропа (см. MobLoot())
	ReferenceLootRows []ReferenceLoot   `json:"reference_loot,omitempty"` // вложенные пулы
	ObstacleRows      []NavObstacle     `json:"world_obstacles"`          // препятствия навмеша (см. Obstacles())
	EventSiteRows     []EventSite       `json:"event_sites"`              // площадки ивентов (см. EventSites())
	NextID            int64             `json:"next_id"`
	NextEventID       int64             `json:"next_event_id"`
}

type jsonAccount struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	PassHash string `json:"pass_hash"`
	Role     int    `json:"role"` // 1 = игрок, 2 = ГМ (задача «роли»)
}

type jsonCharacter struct {
	ID         int64  `json:"id"`
	AccountID  int64  `json:"account_id"`
	Name       string `json:"name"`
	Faction    string `json:"faction"`
	ClassID    string `json:"class_id"`
	ArmorColor string `json:"armor_color"`
	Level      int    `json:"level"`
	XP         int    `json:"xp"`
	Captures   int    `json:"captures"`
	// Таланты персонажа в JSON: {"tactical": {"iron_will": 2}}.
	// Пустая строка нормализуется в "{}".
	Talents string `json:"talents"`
	// Состояние квестов персонажа: {active:{id:[прогресс]}, done:[id]}.
	Quests string `json:"quests"`
	// Инвентарь персонажа: {gold, bags:[{id,count}|null], equipped:{}} —
	// сумки/золото/экипировка в БД (см. REST /api/inventory).
	Inventory    string  `json:"inventory"`
	PosX         float64 `json:"pos_x"`
	PosY         float64 `json:"pos_y"`
	PosZ         float64 `json:"pos_z"`
	PosYaw       float64 `json:"pos_yaw"`
	HasPos       bool    `json:"has_pos"`
	Ammo         int     `json:"ammo"`
	SubFaction   string  `json:"subfaction"`
	ModelPath    string  `json:"model_path"`
	SessionState string  `json:"session_state"`
}

func NewJSONStore(path string) (*JSONStore, error) {
	s := &JSONStore{path: path, NextID: 1, Settings: map[string]string{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil // первый запуск — пустое хранилище
		}
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Settings == nil { // файл старого формата без настроек
		s.Settings = map[string]string{}
	}
	// Старые файлы хранилища не имели ID персонажа — восстанавливаем его,
	// чтобы после миграции на несколько персонажей данные не потерялись.
	used := map[int64]bool{}
	for _, c := range s.Characters {
		if c.ID > 0 {
			used[c.ID] = true
		}
	}
	next := int64(1)
	for i := range s.Characters {
		if s.Characters[i].ID == 0 {
			for used[next] {
				next++
			}
			s.Characters[i].ID = next
			used[next] = true
		}
	}
	return s, nil
}

func (s *JSONStore) persist() error {
	if dir := filepath.Dir(s.path); dir != "." {
		os.MkdirAll(dir, 0o755)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, 0o600)
}

func (s *JSONStore) CreateAccount(login, passHash string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.Login == login {
			return 0, ErrExists
		}
	}
	id := s.NextID
	s.NextID++
	s.Accounts = append(s.Accounts, jsonAccount{ID: id, Login: login, PassHash: passHash})
	return id, s.persist()
}

func (s *JSONStore) GetAccountByLogin(login string) (int64, string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.Login == login {
			role := a.Role
			if role == 0 {
				role = 1 // старые строки без роли — игрок
			}
			return a.ID, a.PassHash, role, nil
		}
	}
	return 0, "", 0, ErrNotFound
}

func jsonCharacterToCharacter(c jsonCharacter) *Character {
	talents := c.Talents
	if talents == "" {
		talents = "{}"
	}
	quests := c.Quests
	if quests == "" {
		quests = "{}"
	}
	inventory := c.Inventory
	if inventory == "" {
		inventory = "{}"
	}
	return &Character{
		ID: c.ID, AccountID: c.AccountID, Name: c.Name, Faction: c.Faction,
		ClassID: c.ClassID, ArmorColor: c.ArmorColor,
		Level: c.Level, XP: c.XP, Captures: c.Captures,
		Talents: talents, Quests: quests, Inventory: inventory,
		PosX: c.PosX, PosY: c.PosY, PosZ: c.PosZ,
		PosYaw: c.PosYaw, HasPos: c.HasPos, Ammo: c.Ammo,
		SubFaction: c.SubFaction, ModelPath: c.ModelPath,
		SessionState: c.SessionState,
	}
}

func (s *JSONStore) GetCharacter(charID int64) (*Character, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.Characters {
		if c.ID == charID {
			return jsonCharacterToCharacter(c), nil
		}
	}
	return nil, ErrNotFound
}

func (s *JSONStore) ListCharacters(accountID int64) ([]*Character, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*Character{}
	for _, c := range s.Characters {
		if c.AccountID == accountID {
			out = append(out, jsonCharacterToCharacter(c))
		}
	}
	return out, nil
}

func (s *JSONStore) CreateCharacter(c *Character) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.Characters {
		if existing.Name == c.Name {
			return ErrExists
		}
	}
	talents := c.Talents
	if talents == "" {
		talents = "{}"
	}
	quests := c.Quests
	if quests == "" {
		quests = "{}"
	}
	inventory := c.Inventory
	if inventory == "" {
		inventory = "{}"
	}
	var nextID int64 = 1
	for _, existing := range s.Characters {
		if existing.ID >= nextID {
			nextID = existing.ID + 1
		}
	}
	if c.ID > 0 {
		nextID = c.ID
	}
	c.ID = nextID
	s.Characters = append(s.Characters, jsonCharacter{
		ID: c.ID, AccountID: c.AccountID, Name: c.Name, Faction: c.Faction,
		ClassID: c.ClassID, ArmorColor: c.ArmorColor,
		Level: c.Level, XP: c.XP, Captures: c.Captures,
		Talents: talents, Quests: quests, Inventory: inventory,
		Ammo: c.Ammo, SubFaction: c.SubFaction, ModelPath: c.ModelPath,
		SessionState: c.SessionState,
	})
	return s.persist()
}

func (s *JSONStore) SaveProgression(charID int64, level, xp, captures int, classID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.Characters {
		if c.ID == charID {
			s.Characters[i].Level = level
			s.Characters[i].XP = xp
			s.Characters[i].Captures = captures
			s.Characters[i].ClassID = classID
			return s.persist()
		}
	}
	return ErrNotFound
}

func (s *JSONStore) SavePosition(charID int64, x, y, z, yaw float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.Characters {
		if c.ID == charID {
			s.Characters[i].PosX = x
			s.Characters[i].PosY = y
			s.Characters[i].PosZ = z
			s.Characters[i].PosYaw = yaw
			s.Characters[i].HasPos = true
			return s.persist()
		}
	}
	return ErrNotFound
}

func (s *JSONStore) SaveSessionState(charID int64, state string) error {
	if state == "" {
		state = "{}"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.Characters {
		if c.ID == charID {
			s.Characters[i].SessionState = state
			return s.persist()
		}
	}
	return ErrNotFound
}

func (s *JSONStore) SaveTalents(charID int64, talents string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if talents == "" {
		talents = "{}"
	}
	for i, c := range s.Characters {
		if c.ID == charID {
			s.Characters[i].Talents = talents
			return s.persist()
		}
	}
	return ErrNotFound
}

// SaveQuestState — состояние квестов персонажа (JSON) в файловое хранилище.
func (s *JSONStore) SaveQuestState(charID int64, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == "" {
		state = "{}"
	}
	for i, c := range s.Characters {
		if c.ID == charID {
			s.Characters[i].Quests = state
			return s.persist()
		}
	}
	return ErrNotFound
}

// GetQuestState — читает состояние квестов персонажа из файлового хранилища.
func (s *JSONStore) GetQuestState(charID int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.Characters {
		if c.ID == charID {
			quests := c.Quests
			if quests == "" {
				quests = "{}"
			}
			return quests, nil
		}
	}
	return "", ErrNotFound
}

// Quests — все определения квестов в порядке добавления (для dev-хранилища
// порядок задаётся сидом; сортировка как в PostgreSQL — по npc_id/sort_order).
func (s *JSONStore) Quests() ([]Quest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Quest, len(s.QuestRows))
	copy(out, s.QuestRows)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].NPCID != out[j].NPCID {
			return out[i].NPCID < out[j].NPCID
		}
		return out[i].SortOrder < out[j].SortOrder
	})
	return out, nil
}

// CreateQuest — новое определение квеста (ErrExists при дубле ID).
func (s *JSONStore) CreateQuest(q *Quest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.QuestRows {
		if e.ID == q.ID {
			return ErrExists
		}
	}
	s.QuestRows = append(s.QuestRows, *q)
	return s.persist()
}

// NPCs — все записи квестодателей (dev-хранилище: в порядке добавления).
func (s *JSONStore) NPCs() ([]NPC, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NPC, len(s.NPCRows))
	copy(out, s.NPCRows)
	return out, nil
}

// CreateNPC — новая запись квестодателя (ErrExists при дубле ID).
func (s *JSONStore) CreateNPC(n *NPC) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.NPCRows {
		if e.ID == n.ID {
			return ErrExists
		}
	}
	s.NPCRows = append(s.NPCRows, *n)
	return s.persist()
}

// UpdateNPCPosition — сохранить положение NPC (ГМ-инструмент).
func (s *JSONStore) UpdateNPCPosition(id string, x, y, z float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.NPCRows {
		if s.NPCRows[i].ID == id {
			s.NPCRows[i].PosX, s.NPCRows[i].PosY, s.NPCRows[i].PosZ = x, y, z
			return s.persist()
		}
	}
	return ErrNotFound
}

// Items — все определения предметов (dev-хранилище: по id).
func (s *JSONStore) Items() ([]Item, error) {
	templates, err := s.ItemTemplates()
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(templates))
	for i := range templates {
		out = append(out, templates[i].ToItem())
	}
	return out, nil
}

// MobLoot — в JSON-хранилище правило goroda хранится в таких же строках;
// по умолчанию пусто (сервер подменяет встроенным конфигом).
func (s *JSONStore) MobLoot() ([]MobLoot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MobLoot, len(s.LootRows))
	copy(out, s.LootRows)
	return out, nil
}

// ReferenceLoot — вложенные пулы в JSON-хранилище.
func (s *JSONStore) ReferenceLoot() ([]ReferenceLoot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ReferenceLoot, len(s.ReferenceLootRows))
	copy(out, s.ReferenceLootRows)
	return out, nil
}

// Mobs — все типы монстров (dev-хранилище: по id).
func (s *JSONStore) Mobs() ([]Mob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Mob, len(s.MobRows))
	copy(out, s.MobRows)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CreateMob — новый тип монстра (ErrExists при дубле ID).
func (s *JSONStore) CreateMob(m *Mob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.MobRows {
		if e.ID == m.ID {
			return ErrExists
		}
	}
	s.MobRows = append(s.MobRows, *m)
	return s.persist()
}

// BackfillMobTexts — дозаписать фразы/крики мобов в строки старого формата
// (файл без колонок yells): как и в PostgreSQL, только если тексты пустые —
// заполненные админом/игроком значения не перетираются. Идемпотентно.
func (s *JSONStore) BackfillMobTexts(defaults []Mob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for i := range defaults {
		d := defaults[i]
		if len(d.Yells) == 0 && d.YellDeath == "" && d.YellEscaped == "" {
			continue
		}
		for j := range s.MobRows {
			m := &s.MobRows[j]
			if m.ID != d.ID || len(m.Yells) != 0 || m.YellDeath != "" || m.YellEscaped != "" {
				continue
			}
			m.Yells = append([]string(nil), d.Yells...)
			m.YellDeath, m.YellEscaped = d.YellDeath, d.YellEscaped
			changed = true
		}
	}
	if changed {
		_ = s.persist()
	}
}

// MobSpawns — точки спавна (dev-хранилище: по id).
func (s *JSONStore) MobSpawns() ([]MobSpawn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MobSpawn, len(s.MobSpawnRows))
	copy(out, s.MobSpawnRows)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CreateMobSpawn — новая точка спавна (ErrExists при дубле ID).
func (s *JSONStore) CreateMobSpawn(sp *MobSpawn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.MobSpawnRows {
		if e.ID == sp.ID {
			return ErrExists
		}
	}
	s.MobSpawnRows = append(s.MobSpawnRows, *sp)
	return s.persist()
}

// DeleteMobSpawn — убрать точку спавна (ГМ-команда .npc del).
func (s *JSONStore) DeleteMobSpawn(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.MobSpawnRows {
		if e.ID == id {
			s.MobSpawnRows = append(s.MobSpawnRows[:i], s.MobSpawnRows[i+1:]...)
			return s.persist()
		}
	}
	return ErrNotFound
}

// Obstacles — препятствия мира (навмеш), по id.
func (s *JSONStore) Obstacles() ([]NavObstacle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NavObstacle, len(s.ObstacleRows))
	copy(out, s.ObstacleRows)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CreateObstacle — новое препятствие (ErrExists при дубле ID; сид укрытий).
func (s *JSONStore) CreateObstacle(o *NavObstacle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.ObstacleRows {
		if e.ID == o.ID {
			return ErrExists
		}
	}
	s.ObstacleRows = append(s.ObstacleRows, *o)
	return s.persist()
}

func (s *JSONStore) GetSettings() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.Settings))
	for k, v := range s.Settings {
		out[k] = v
	}
	return out, nil
}

func (s *JSONStore) SetSetting(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Settings == nil {
		s.Settings = map[string]string{}
	}
	s.Settings[key] = value
	return s.persist()
}

// История запусков ивентов больше не пишется (см. EventSite): поле Events
// JSONStore осталось для чтения старых файлов хранилища.

func (s *JSONStore) CreateEventSite(site *EventSite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.EventSiteRows {
		if e.ID == site.ID {
			return ErrExists
		}
	}
	s.EventSiteRows = append(s.EventSiteRows, *site)
	return s.persist()
}

func (s *JSONStore) EventSites() ([]EventSite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]EventSite, len(s.EventSiteRows))
	copy(out, s.EventSiteRows)
	return out, nil
}

func (s *JSONStore) SaveEventSiteOwner(siteID, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.EventSiteRows {
		if s.EventSiteRows[i].ID != siteID {
			continue
		}
		s.EventSiteRows[i].Owner = owner
		return s.persist()
	}
	return ErrNotFound
}

func (s *JSONStore) SaveEventSiteState(siteID, status string, at time.Time,
	result string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.EventSiteRows {
		if s.EventSiteRows[i].ID != siteID {
			continue
		}
		if status == "active" {
			t := at
			s.EventSiteRows[i].Status = "active"
			s.EventSiteRows[i].StartedAt = &t
			s.EventSiteRows[i].FinishedAt = nil
			s.EventSiteRows[i].LastResult = ""
		} else {
			t := at
			s.EventSiteRows[i].Status = "idle"
			s.EventSiteRows[i].FinishedAt = &t
			s.EventSiteRows[i].LastResult = result
		}
		return s.persist()
	}
	return ErrNotFound
}
