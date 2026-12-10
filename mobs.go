// Монстры в БД (таблицы mobs + mob_spawns): типы монстров (статы ИИ,
// награда, внешний вид) и точки их спавна. Сервер перечитывает обе таблицы
// каждые 30 секунд (reloadDefs) — новый монстр появляется у всех игроков
// без рестарта: админ INSERT-ит строку в mobs и mob_spawns, клиенты видят
// type в снимке врагов и подтягивают определения через GET /api/mobs.
package main

import (
	"log"
	"net/http"
)

// Статы монстров (mobs.hp / melee_damage / ranged_damage / xp) — ИТОГОВЫЕ:
// сервер использует их как есть, без скалирования по level. Уровень нужен
// только для подписи над головой и затухания опыта у high-level игроков
// (клиент: ProgressionSystem.scaled_kill_xp). Игроки масштабируются отдельно
// на клиенте: +15 HP/ур и +5% урона/ур (Scripts/progression.gd).

// mobGroundY — высота земли под мобом из общего с клиентом heightmap.
// Небольшой отступ не даёт модели уйти в рельеф. Все спавны и каждый шаг
// ИИ обязаны писать Y именно отсюда: иначе мобы оказываются под землёй на
// холмах и висят в воздухе в низинах.
func mobGroundY(x, z float64) float64 {
	return navHeight(x, z) + 0.05
}

// defaultMobs — базовые типы монстров (идемпотентный сид по ID; админские
// строки не трогает). HP/урон/XP — итоговые значения (БД = истина); Level —
// уровень: показывается над головой и режет опыт высоким игрокам
// (клиент: ProgressionSystem.scaled_kill_xp).
var defaultMobs = []Mob{
	{ID: "termagant", Name: "ТЕРМАГАУНТ", Rarity: "normal", Level: 3, HP: 58, XP: 25,
		KillTag: "tyranid", Faction: "tyranid",
		Model: "res://assets/models/dow2/armor/termagaunt_armour_common.gltf",
		Speed: 3.2, Aggro: 25, MeleeRange: 2.2, MeleeDamage: 11.54,
		RangedRange: 14, RangedDamage: 13.15, AttackCD: 1.6, RespawnSec: 30,
		Color: "#6a7a4a", EyeColor: "#aaff44", Scale: 1.0},
	// Страж ритуала (id cultist): кроваво-красный демон, крепче и выше
	// обычного тиранида. Имя/модель/цвета — как в текущей БД (mobs).
	{ID: "cultist", Name: "СТРАЖ РИТУАЛА", Rarity: "normal", Level: 5, HP: 41, XP: 21,
		KillTag: "chaos", Faction: "tyranid",
		Model: "res://assets/models/dow2/units/scenes/bloodletter.tscn",
		Speed: 3.2, Aggro: 25, MeleeRange: 2.2, MeleeDamage: 9.38,
		RangedRange: 14, RangedDamage: 10, AttackCD: 1.6, RespawnSec: 30,
		Color: "#5a1210", EyeColor: "#ff5a1f", Scale: 1.15},
	// Редкий монстр (rarity=rare): появляется не всегда (шанс точки спавна),
	// патрулирует территорию вокруг точки (wander_radius — как рарники в WoW),
	// крепче и быстрее, объявляется в общем чате, даёт много опыта и
	// щедрый дроп (клиент: жёлтое имя + бонусы лута по rarity).
	{ID: "rare_beast", Name: "КАРНИФЕКС", Rarity: "rare", Level: 10, HP: 195, XP: 60,
		KillTag: "tyranid", Faction: "tyranid",
		Model: "res://assets/models/dow2/armor/carnifex_armour_common.gltf",
		Speed: 4.2, Aggro: 30, MeleeRange: 3.0, MeleeDamage: 15.64,
		RangedRange: 0, RangedDamage: 0, AttackCD: 1.4, RespawnSec: 1000,
		WanderRadius: 25,
		Color:        "#7a4a3a", EyeColor: "#ff4026", Scale: 1.0},
	// МИРОВОЙ БОСС (глобальный ивент, events.go): гигант (scale 5.5), огромный
	// запас HP, сильный урон, широкое агро. Спавнится только ивентом на своей
	// площадке (event_sites, kind='boss'), не респавнится сам (noRespawn),
	// КРИЧИТ на всю карту (type=chat, yell=true) пока жив. Редкость elite —
	// клиент красит имя в фиолетовый и даёт щедрый лут.
	// Фразы (Yells/YellDeath/YellEscaped) лежат ТОЛЬКО в БД: сид заливает их
	// при первом старте, дальше админ правит SQL-ом — сервер читает через
	// mobDef() (см. events.go, bossYells в коде больше нет).
	{ID: "world_boss", Name: "ПРАВЯЩИЙ УМ", Rarity: "elite", Level: 20, HP: 3654, XP: 70,
		KillTag: "tyranid", Faction: "tyranid", Model: "res://assets/models/dow2/armor/hive_tyrant_armour_rare.gltf",
		Speed: 2.6, Aggro: 60, MeleeRange: 4.5, MeleeDamage: 40.58,
		RangedRange: 20, RangedDamage: 14.75, AttackCD: 2.0, RespawnSec: 3600,
		WanderRadius: 14,
		Color:        "#5a4a7a", EyeColor: "#ff2b1f", Scale: 1.0,
		Yells: []string{
			"СМЕРТНЫЙ РОЙ ГЛОТАЕТ ЭТОТ МИР — КАЖДЫЙ ВАШ ВДОХ ПОСЛЕДНИЙ!",
			"ВАША ИМПЕРИЯ УЖЕ ТРУП. МЫ ЛИШЬ ДОЕДАЕМ КОСТИ!",
			"КТО-ТО ОСМЕЛИТСЯ СТОЯТЬ ПЕРЕДО МНОЙ? ВЫПРЯМИСЬ И УМРИ!",
			"ГЕНЕСЕАЛ ВЪЕДАЕТСЯ В КАЖДЫЙ ТВОЙ ВДОХ. СКОРО ТЫ СТАНЕШЬ ОДНИМ ИЗ НАС!",
			"НЕ БЕГИ, ЧЕЛОВЕК. БЕГ ТОЛЬКО ЗАСТАВИТ МЕНЯ СМЕЯТЬСЯ.",
			"ХОРДА ГОЛОДНА. ВАША ПЛОТЬ — ПЕРВОЕ ПОДНОШЕНИЕ!",
		},
		YellDeath:   "ХР-Р-Р... ТЫ... УБИЛ МЕНЯ?..",
		YellEscaped: "МЫ ВЕРНЁМСЯ... ХОРДА ВСЕГДА ВЕРНЁТСЯ..."},
	// ЗОАНТРОП — обычный тиранид роя (id из БД: zoanthrope). Раньше строка
	// называлась imperial_guard; id выровнен с таблицей mobs, чтобы спавны
	// e46/e47 и остальные ссылки не падали в fallback.
	{ID: "zoanthrope", Name: "ЗОАНТРОП", Rarity: "normal", Level: 6,
		HP: 73, XP: 29, KillTag: "tyranid", Faction: "tyranid",
		Model: "res://assets/models/dow2/armor/zoanthrope_armour_common.gltf",
		Speed: 3.0, Aggro: 25, MeleeRange: 2.2, MeleeDamage: 10.5,
		RangedRange: 16, RangedDamage: 13.5, AttackCD: 1.8, RespawnSec: 30,
		Color: "#4a6a7a", EyeColor: "#7ac0ff", Scale: 1.0},
	// Пехота Империума и Хаоса — гуманоиды с риггованной моделью DoW1 из
	// mobs.model (см. enemy_config). kill_tag=tyranid: идут в счёт квестов
	// на «убито тиранидов» — это просто разные виды врагов роя/оккупантов.
	{ID: "imperial_infantry", Name: "Имперский пехотинец", Rarity: "normal", Level: 8,
		HP: 62, XP: 40, KillTag: "tyranid", Faction: "sm",
		Model: "res://assets/models/dow/all_models/w40k/common/units/imperial_guard_guardsman.glb",
		Speed: 3.0, Aggro: 28, MeleeRange: 2.2, MeleeDamage: 10.0,
		RangedRange: 18, RangedDamage: 7.5, AttackCD: 1.7, RespawnSec: 45,
		Color: "#3a4a6b", EyeColor: "#7ac0ff", Scale: 1.0},
	{ID: "chaos_infantry", Name: "Хаос пехота", Rarity: "normal", Level: 8,
		HP: 60, XP: 40, KillTag: "tyranid", Faction: "chaos",
		Model: "res://assets/models/dow/units/chaos_space_marine.glb",
		Speed: 3.1, Aggro: 28, MeleeRange: 2.2, MeleeDamage: 11.0,
		RangedRange: 16, RangedDamage: 7.0, AttackCD: 1.7, RespawnSec: 45,
		Color: "#6a2a2a", EyeColor: "#ff6a2b", Scale: 1.0},
}

// defaultSpawns — стартовые точки спавна (карта 600x500, |z| < 150: мобы
// держатся вне полосы баз). Идемпотентный сид по ID. Позиции сверены с
// навмешем (режим -nav): каждая точка на проходимой достижимой ячейке.
var defaultSpawns = []MobSpawn{
	{ID: "e1", MobID: "termagant", X: -60, Z: -90},
	{ID: "e2", MobID: "termagant", X: 60, Z: -90},
	{ID: "e3", MobID: "termagant", X: -107, Z: -47},
	{ID: "e4", MobID: "termagant", X: 140, Z: -60},
	{ID: "e5", MobID: "termagant", X: 0, Z: -60},
	{ID: "e6", MobID: "termagant", X: -90, Z: -20},
	{ID: "e7", MobID: "termagant", X: 90, Z: -20},
	{ID: "e8", MobID: "termagant", X: -180, Z: 20},
	{ID: "e9", MobID: "termagant", X: 180, Z: 20},
	{ID: "e10", MobID: "termagant", X: -50, Z: 30},
	{ID: "e11", MobID: "termagant", X: 30, Z: 100},
	{ID: "e12", MobID: "termagant", X: 0, Z: 120},
	{ID: "e13", MobID: "termagant", X: -70, Z: 120},
	{ID: "e14", MobID: "termagant", X: -140, Z: 90},
	{ID: "e15", MobID: "termagant", X: -138, Z: -9},
	{ID: "e16", MobID: "termagant", X: 180, Z: -110},
	{ID: "e17", MobID: "termagant", X: -111, Z: 149},
	{ID: "e18", MobID: "cultist", X: 107, Z: 149},
	// Редкие точки: respawn_chance 0.05 — при (ре)спавне шанс появления,
	// не вышло — точка молчит respawn_sec (300) и пробует снова.
	{ID: "r1", MobID: "rare_beast", X: -160, Z: -140, RespawnChance: 0.05},
	{ID: "r2", MobID: "rare_beast", X: 200, Z: 90, RespawnChance: 0.05},
	{ID: "r3", MobID: "rare_beast", X: 49, Z: 149, RespawnChance: 0.05},
	// --- Плотная сеть тиранидов по всей карте (позиции сверены с навмешем) ---
	{ID: "e19", MobID: "termagant", X: -220, Z: -140},
	{ID: "e20", MobID: "termagant", X: -160, Z: -120},
	{ID: "e21", MobID: "termagant", X: -120, Z: -100},
	{ID: "e22", MobID: "termagant", X: -80, Z: -80},
	{ID: "e23", MobID: "termagant", X: -40, Z: -60},
	{ID: "e24", MobID: "termagant", X: 20, Z: -80},
	{ID: "e25", MobID: "termagant", X: 80, Z: -100},
	{ID: "e26", MobID: "termagant", X: 140, Z: -120},
	{ID: "e27", MobID: "termagant", X: 200, Z: -60},
	{ID: "e28", MobID: "termagant", X: -220, Z: -20},
	{ID: "e29", MobID: "termagant", X: -160, Z: 0},
	{ID: "e30", MobID: "termagant", X: -120, Z: 20},
	{ID: "e31", MobID: "termagant", X: -60, Z: 40},
	{ID: "e32", MobID: "termagant", X: 0, Z: 60},
	{ID: "e33", MobID: "termagant", X: 60, Z: 40},
	{ID: "e34", MobID: "termagant", X: 140, Z: 60},
	{ID: "e35", MobID: "termagant", X: 220, Z: 20},
	{ID: "e36", MobID: "termagant", X: -200, Z: 80},
	{ID: "e37", MobID: "termagant", X: -160, Z: 100},
	{ID: "e38", MobID: "termagant", X: -100, Z: 120},
	{ID: "e39", MobID: "termagant", X: -40, Z: 140},
	{ID: "e40", MobID: "termagant", X: 40, Z: 120},
	{ID: "e41", MobID: "termagant", X: 80, Z: 100},
	{ID: "e42", MobID: "termagant", X: 180, Z: 140},
	{ID: "e43", MobID: "cultist", X: -140, Z: -40},
	{ID: "e44", MobID: "cultist", X: 120, Z: 0},
	{ID: "e45", MobID: "cultist", X: 160, Z: 80},
	{ID: "e46", MobID: "zoanthrope", X: -60, Z: 20},
	{ID: "e47", MobID: "zoanthrope", X: 100, Z: -40},
	{ID: "r4", MobID: "rare_beast", X: -120, Z: 140, RespawnChance: 0.05},
	{ID: "r5", MobID: "rare_beast", X: 140, Z: -140, RespawnChance: 0.05},
	// --- Пехота: гуманоидные враги поверх роя ---
	{ID: "i1", MobID: "imperial_infantry", X: -100, Z: -40},
	{ID: "i2", MobID: "imperial_infantry", X: -20, Z: 0},
	{ID: "i3", MobID: "imperial_infantry", X: 60, Z: 60},
	{ID: "i4", MobID: "imperial_infantry", X: 180, Z: -20},
	{ID: "i5", MobID: "imperial_infantry", X: -180, Z: 120},
	{ID: "i6", MobID: "imperial_infantry", X: 20, Z: 140},
	{ID: "c1", MobID: "chaos_infantry", X: 100, Z: 20},
	{ID: "c2", MobID: "chaos_infantry", X: -140, Z: 80},
	{ID: "c3", MobID: "chaos_infantry", X: 40, Z: -120},
	{ID: "c4", MobID: "chaos_infantry", X: -60, Z: -100},
	{ID: "c5", MobID: "chaos_infantry", X: 160, Z: 100},
	{ID: "c6", MobID: "chaos_infantry", X: -200, Z: 60},
}

// seedMobs — влить недостающие типы монстров в БД (идемпотентно по ID).
func seedMobs(store Storage) {
	seeded := 0
	for i := range defaultMobs {
		m := defaultMobs[i]
		if err := store.CreateMob(&m); err != nil {
			if err == ErrExists {
				continue
			}
			log.Printf("монстры: сид %s: %v", m.ID, err)
			continue
		}
		seeded++
	}
	if seeded > 0 {
		log.Printf("монстры: добавлено типов в БД: %d", seeded)
	}
	// Тексты/крики мобов (задача «фразы только в БД»): у PostgreSQL это
	// миграция в schema (guarded UPDATE), JSON-файл старого формата доводим здесь.
	if js, ok := store.(*JSONStore); ok {
		js.BackfillMobTexts(defaultMobs)
	}
}

// seedMobSpawns — влить недостающие точки спавна в БД (идемпотентно по ID).
func seedMobSpawns(store Storage) {
	seeded := 0
	for i := range defaultSpawns {
		sp := defaultSpawns[i]
		if err := store.CreateMobSpawn(&sp); err != nil {
			if err == ErrExists {
				continue
			}
			log.Printf("спавн: сид %s: %v", sp.ID, err)
			continue
		}
		seeded++
	}
	if seeded > 0 {
		log.Printf("спавн: добавлено точек в БД: %d", seeded)
	}
}

// warnMissingMobSpawns — предупредить (один раз на mob_id) о точках спавна,
// которые ссылаются на отсутствующий в mobs тип. Такая точка сейчас молча
// получает fallbackMob (другое имя/модель/статы) — это ровно тот случай,
// когда «в БД лежит не то, что видно в игре». Вызывается под мьютексом.
func (em *EnemyManager) warnMissingMobSpawns(spawns []MobSpawn) {
	if em.warnedMissing == nil {
		em.warnedMissing = make(map[string]bool)
	}
	for _, sp := range spawns {
		if _, ok := em.mobs[sp.MobID]; ok || em.warnedMissing[sp.MobID] {
			continue
		}
		em.warnedMissing[sp.MobID] = true
		log.Printf("спавн %s: тип %q отсутствует в mobs — используется fallback; "+
			"исправьте mob_spawns.mob_id или добавьте строку в mobs", sp.ID, sp.MobID)
	}
}

// apiGetMobs — GET /api/mobs: все типы монстров (публично: клиент рисует
// по ним тела из примитивов и берёт награду xp/kill_tag). Статы отдаются
// ровно как в БД — без скалирования по уровню.
func apiGetMobs(store Storage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mobs, err := store.Mobs()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось получить монстров: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"mobs": mobs})
	}
}
