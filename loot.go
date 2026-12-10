package main

// Loot: правила дропа с монстов (mob_loot / reference_loot) и их исполнение.
//
// Serbia: quest_id != "" — предмет роллится только если квест активен;
// max_owned > 0 — не дропать сверх лимита; group_id > 0 — из группы выпадает
// ровно один предмет; reference_id — вложенный пул; drop_scope='per_party' —
// один ролл на группу (отправителей урона).
//
// Таблицы читаются при старте и кэшируются, как и каталог предметов.
// Если БД ещё не мигрирована (нет колонок reference_id/drop_scope или нет
// строк), используется встроенный конфиг, совпадающий с server/mob_loot_migration.sql.

import (
	"encoding/json"
	"log"
	"math/rand"
	"sort"
	"sync"
)

// MobLoot — строка mob_loot.
type MobLoot struct {
	ID          int     `json:"id"`
	MobID       string  `json:"mob_id"`
	ItemEntry   int     `json:"item_entry"`
	Chance      float64 `json:"chance"`
	GroupID     int     `json:"group_id"`
	MinCount    int     `json:"min_count"`
	MaxCount    int     `json:"max_count"`
	QuestID     string  `json:"quest_id,omitempty"`
	MaxOwned    int     `json:"max_owned"`
	ReferenceID int     `json:"reference_id,omitempty"`
	DropScope   string  `json:"drop_scope,omitempty"`
	Comment     string  `json:"comment,omitempty"`
}

// ReferenceLoot — строка reference_loot.
type ReferenceLoot struct {
	ID        int     `json:"id"`
	Name      string  `json:"name"`
	ItemEntry int     `json:"item_entry"`
	Chance    float64 `json:"chance"`
	GroupID   int     `json:"group_id"`
	MinCount  int     `json:"min_count"`
	MaxCount  int     `json:"max_count"`
	QuestID   string  `json:"quest_id,omitempty"`
	MaxOwned  int     `json:"max_owned"`
	Comment   string  `json:"comment,omitempty"`
}

// DroppedItem — DTO для клиента (汇总 в сообщении type="loot").
type DroppedItem struct {
	Entry    int    `json:"item_entry"`
	ID       string `json:"id"` // slug,human-readable
	Count    int    `json:"count"`
	Name     string `json:"name,omitempty"`
	Quality  string `json:"quality,omitempty"`
	Icon     string `json:"icon,omitempty"`
	IconPath string `json:"icon_path,omitempty"`
	Quest    bool   `json:"quest,omitempty"`
}

// LootCache — кэッシュ правил дропа.
type LootCache struct {
	mu  sync.RWMutex
	mob map[string][]MobLoot
	ref map[int][]ReferenceLoot
}

var lootCache = &LootCache{mob: map[string][]MobLoot{}, ref: map[int][]ReferenceLoot{}}

type lootSeed struct {
	mobID   string
	slug    string
	chance  float64
	group   int
	min     int
	max     int
	quest   string
	maxOwn  int
	refID   int
	comment string
}

// defaultMobLoot — совпадает с сидом в mob_loot_migration.sql.
var defaultMobLoot = []lootSeed{
	{"termagant", "blood_offering", 50, 0, 1, 2, "", 0, 0, "кровь ритуала"},
	{"termagant", "bolter_scrap", 100, 0, 1, 1, "q_sm_salvage", 3, 0, "квестовые детали болтера"},
	{"termagant", "anchor_fragment", 60, 1, 1, 1, "", 0, 0, "группа: якорь"},
	{"termagant", "plasteel", 40, 1, 1, 2, "", 0, 0, "группа: пластисталь"},
	{"cultist", "bolter_scrap", 100, 0, 1, 1, "q_sm_salvage", 3, 0, "квестовые детали болтера"},
	{"cultist", "chaos_acc_blood_orb", 35, 0, 1, 1, "", 0, 0, "кровавая сфера"},
	{"cultist", "chaos_acc_power_chaos", 70, 2, 1, 1, "", 0, 0, "группа: мощь"},
	{"cultist", "chainsword", 30, 2, 1, 1, "", 0, 0, "группа: цепной меч"},
	{"chaos_infantry", "bolt_ammo", 30, 0, 2, 5, "", 0, 0, "патроны"},
	{"chaos_infantry", "bolter_scrap", 100, 0, 1, 1, "q_sm_salvage", 3, 0, "квестовые детали болтера"},
	{"imperial_infantry", "plasteel", 45, 0, 1, 2, "", 0, 0, "пластисталь"},
	{"imperial_infantry", "chainsword_sm", 20, 0, 1, 1, "", 0, 0, "цепной меч СМ"},
	{"zoanthrope", "plasteel", 55, 0, 1, 3, "", 0, 0, "пластисталь"},
	{"zoanthrope", "bolt_ammo", 40, 0, 2, 4, "", 0, 0, "патроны"},
	{"rare_beast", "anchor_fragment", 20, 0, 1, 1, "", 0, 0, "редкий предмет"},
	{"rare_beast", "bolter_gun_sm", 50, 3, 1, 1, "", 0, 0, "группа: болтер"},
	{"rare_beast", "sm_apoth_chainsword_rare", 50, 3, 1, 1, "", 0, 0, "группа: цепной меч"},
	{"world_boss", "blood_offering", 100, 0, 3, 5, "", 0, 0, "гарантированная кровь"},
	{"world_boss", "bolter_gun_sm", 60, 4, 1, 1, "", 0, 0, "группа: болтер"},
	{"world_boss", "chaos_acc_power_chaos", 40, 4, 1, 1, "", 0, 0, "группа: мощь"},
	{"vraksian_traitor", "blood_offering", 25, 0, 1, 1, "", 0, 0, "обычный дроп"},
	{"vraksian_traitor", "", 60, 0, 1, 1, "", 0, 1, "вложенный пул тиранида"},
}

var defaultReferenceLoot = []ReferenceLoot{
	{ID: 1, Name: "tyranid_biomas/blood", ItemEntry: 24, Chance: 60, GroupID: 2, MinCount: 1, MaxCount: 2},
	{ID: 1, Name: "tyranid_biomas/anchor", ItemEntry: 8, Chance: 40, GroupID: 2, MinCount: 1, MaxCount: 1},
	{ID: 1, Name: "tyranid_biomas/power", ItemEntry: 29, Chance: 60, GroupID: 2, MinCount: 1, MaxCount: 1},
}

// reloadLootCache загружает правила из хранилища, при отсутствии — встроенный конфиг.
func reloadLootCache(store Storage) {
	cache := &LootCache{mob: map[string][]MobLoot{}, ref: map[int][]ReferenceLoot{}}
	if store != nil {
		if rows, err := store.ReferenceLoot(); err == nil {
			for _, r := range rows {
				cache.ref[r.ID] = append(cache.ref[r.ID], r)
			}
		} else {
			log.Printf("loot: reference_loot недоступен (%v) — встроенный конфиг", err)
		}
		if rows, err := store.MobLoot(); err == nil && len(rows) > 0 {
			for _, r := range rows {
				if r.DropScope == "" {
					r.DropScope = "per_player"
				}
				cache.mob[r.MobID] = append(cache.mob[r.MobID], r)
			}
		} else {
			log.Printf("loot: mob_loot пуст/недоступен (%v) — встроенный конфиг", err)
		}
	}
	if len(cache.mob) == 0 {
		for _, s := range defaultMobLoot {
			entry := 0
			if s.slug != "" {
				if t, ok := itemCatalog.BySlug(s.slug); ok {
					entry = t.Entry
				}
			}
			cache.mob[s.mobID] = append(cache.mob[s.mobID], MobLoot{
				MobID: s.mobID, ItemEntry: entry, Chance: s.chance,
				GroupID: s.group, MinCount: s.min, MaxCount: s.max,
				QuestID: s.quest, MaxOwned: s.maxOwn, ReferenceID: s.refID,
				DropScope: "per_player", Comment: s.comment,
			})
		}
	}
	if len(cache.ref) == 0 {
		for _, r := range defaultReferenceLoot {
			cache.ref[r.ID] = append(cache.ref[r.ID], r)
		}
	}
	lootCache.mu.Lock()
	lootCache.mob = cache.mob
	lootCache.ref = cache.ref
	lootCache.mu.Unlock()
	log.Printf("loot: загружено %d типов монстров, %d вложенных пулов", len(cache.mob), len(cache.ref))
}

// activeQuests —多一些 active quest ids из состояния игрока в БД.
func activeQuests(store Storage, charID int64) map[string]bool {
	out := map[string]bool{}
	if store == nil || charID == 0 {
		return out
	}
	raw, err := store.GetQuestState(charID)
	if err != nil || raw == "" {
		return out
	}
	var st struct {
		Active map[string]json.RawMessage `json:"active"`
		Done   []string                   `json:"done"`
	}
	if json.Unmarshal([]byte(raw), &st) != nil {
		return out
	}
	for id := range st.Active {
		out[id] = true
	}
	for _, id := range st.Done {
		delete(out, id) // сданный квест больше не даёт предмет
	}
	return out
}

// ownedCounts — сколько предметов每种 entry уже у игрока (сумка + экипировка).
func ownedCounts(store Storage, charID int64) map[int]int {
	out := map[int]int{}
	if store == nil || charID == 0 {
		return out
	}
	inv, err := store.LoadInventory(charID)
	if err != nil {
		return out
	}
	for _, it := range inv.Bags {
		if it == nil {
			continue
		}
		entry := it.TemplateEntry
		if entry == 0 && it.Slug != "" {
			if t, ok := itemCatalog.BySlug(it.Slug); ok {
				entry = t.Entry
			}
		}
		if entry > 0 {
			out[entry] += it.Count
		}
	}
	for _, it := range inv.Equipped {
		if it == nil {
			continue
		}
		entry := it.TemplateEntry
		if entry == 0 && it.Slug != "" {
			if t, ok := itemCatalog.BySlug(it.Slug); ok {
				entry = t.Entry
			}
		}
		if entry > 0 {
			out[entry] += it.Count
		}
	}
	return out
}

type lootCandidate struct {
	entry   int
	chance  float64
	min     int
	max     int
	questID string
	maxOwn  int
}

// RollLoot — чистый ролл: active — активные квесты игрока, owned — уже имеющиеся
// предметы. Возвращает список предметов (может быть пустым).
func RollLoot(mobID string, active map[string]bool, owned map[int]int) []DroppedItem {
	lootCache.mu.RLock()
	rows := append([]MobLoot(nil), lootCache.mob[mobID]...)
	refs := lootCache.ref
	lootCache.mu.RUnlock()
	if len(rows) == 0 {
		return nil
	}

	independent := []lootCandidate{}
	groups := map[int][]lootCandidate{}
	add := func(c lootCandidate, group int) {
		if c.questID != "" && !active[c.questID] {
			return
		}
		if c.maxOwn > 0 && owned[c.entry] >= c.maxOwn {
			return
		}
		if group == 0 {
			independent = append(independent, c)
		} else {
			groups[group] = append(groups[group], c)
		}
	}

	for _, r := range rows {
		if r.ItemEntry > 0 {
			add(lootCandidate{r.ItemEntry, r.Chance, r.MinCount, r.MaxCount, r.QuestID, r.MaxOwned}, r.GroupID)
			continue
		}
		if r.ReferenceID > 0 {
			for _, sub := range refs[r.ReferenceID] {
				add(lootCandidate{sub.ItemEntry, sub.Chance, sub.MinCount, sub.MaxCount, sub.QuestID, sub.MaxOwned}, r.GroupID)
			}
		}
	}

	var out []DroppedItem
	emit := func(c lootCandidate) {
		n := c.min
		if c.max > c.min {
			n += rand.Intn(c.max - c.min + 1)
		}
		out = append(out, droppedItem(c.entry, n, c.questID != ""))
	}
	roll := func() float64 { return rand.Float64() * 100 }

	for _, c := range independent {
		if roll() < c.chance {
			emit(c)
		}
	}
	// Из每组 ровно один предмет: сначала шанс открытия группы = сумма chance,
	// затем взвешенный выбор внутри.
	groupIDs := make([]int, 0, len(groups))
	for id := range groups {
		groupIDs = append(groupIDs, id)
	}
	sort.Ints(groupIDs)
	for _, id := range groupIDs {
		cands := groups[id]
		total := 0.0
		for _, c := range cands {
			total += c.chance
		}
		if total <= 0 || roll() >= total {
			continue
		}
		pick := rand.Float64() * total
		acc := 0.0
		chosen := cands[len(cands)-1]
		for _, c := range cands {
			acc += c.chance
			if pick < acc {
				chosen = c
				break
			}
		}
		emit(chosen)
	}
	return out
}

func droppedItem(entry int, count int, quest bool) DroppedItem {
	d := DroppedItem{Entry: entry, Count: count, Quest: quest}
	if entry > 0 {
		if t, ok := itemCatalog.ByEntry(entry); ok {
			d.ID = t.Slug
			d.Name = t.Name
			d.Quality = t.StatStr("rarity", "")
			d.Icon = t.StatStr("icon", "")
			d.IconPath = t.StatStr("icon_path", "")
		}
	}
	return d
}

// RollLootForPlayer — ролл для одного игрока с учётом его квестов и сумки.
func (h *Hub) RollLootForPlayer(mobID, playerID string) []DroppedItem {
	c := h.clientByID(playerID)
	if c == nil || h.store == nil {
		return nil
	}
	return RollLoot(mobID, activeQuests(h.store, c.accountID), ownedCounts(h.store, c.accountID))
}

// killerOf — кто считается убийцей: только игрок, нанёсший последний урон
// с credit=true. Урон турели/ловушки/другого моба права на лут не даёт.
func killerOf(attackerID string, credit bool) string {
	if !credit || attackerID == "" {
		return ""
	}
	return attackerID
}

// grantKillLoot — лут персональный: его получает только тот игрок, который
// нанёс последний урон с credit=true. Противоположному игроку, турели и
// ловушке пакет type="loot" не уходит вообще (клетка просто не создаётся).
func (h *Hub) grantKillLoot(enemyID, mobID, killerID string, x, y, z float64) {
	if h == nil || killerID == "" {
		return
	}
	items := h.RollLootForPlayer(mobID, killerID)
	if len(items) == 0 {
		return
	}
	h.sendTo(killerID, Message{
		Type: "loot",
		ID:   enemyID,
		Loot: items,
		Pos:  []float64{x, y, z},
	})
}
