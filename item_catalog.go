// Справочник предметов: item_template (read-only кэш) + item_instance /
// character_inventory (экземпляры и их позиции у персонажа).
//
// Старая таблица the legacy item catalog больше не используется: все шаблоны читаются
// из item_template, конкретные стаки/прочность — из item_instance.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// itemTemplatesJSON — снимок item_template (entry + stats), встроенный в
// бинарник. Используется только в dev-режиме без PostgreSQL; в БД каталог
// заливается отдельным файлом server/item_template.sql.
//
//go:embed item_templates.json
var itemTemplatesJSON []byte

// armorGearJSON — набор брони игрока (res://assets/Gears/armor), дополняющий
// встроенный снимок. Только dev-режим; в PostgreSQL те же записи заливает
// server/armor_gear.sql.
//
//go:embed armor_gear.json
var armorGearJSON []byte

// armorNativeJSON - родные части юнит-моделей DoW (space_marine.glb,
// chaos_space_marine.glb): торс, шлем, наплечники, оружие и т.д. Как и
// armor_gear.json, это dev-снимок; в PostgreSQL данные лежат в
// server/armor_native.sql.
//
//go:embed armor_native.json
var armorNativeJSON []byte

// ItemTemplate - шаблон предмета ("тип"), строка public.item_template.
type ItemTemplate struct {
	Entry          int            `json:"entry"`
	Slug           string         `json:"slug"` // старый строковый id (алиас)
	Name           string         `json:"name"`
	Description    string         `json:"description"`
	Quality        int            `json:"quality"` // 0..7 poor..heirloom
	ItemLevel      int            `json:"item_level"`
	RequiredLevel  int            `json:"required_level"`
	ItemClass      int            `json:"item_class"`    // 0..15
	ItemSubclass   int            `json:"item_subclass"` // 0..
	InventoryType  int            `json:"inventory_type"`
	MaxStack       int            `json:"max_stack"`
	ContainerSlots int            `json:"container_slots"`
	DisplayID      *int           `json:"display_id"`
	IconFileDataID *int           `json:"icon_file_data_id"`
	BuyPrice       int64          `json:"buy_price"`
	SellPrice      int64          `json:"sell_price"`
	IsSoulbound    bool           `json:"is_soulbound"`
	Stats          map[string]any `json:"stats"`
}

// ItemInstance - конкретный экземпляр (public.item_instance).
// owner_guid = владелец/привязка (soulbound); NULL — предмет свободен.
type ItemInstance struct {
	GUID             int64          `json:"guid"`
	ItemEntry        int            `json:"item_entry"`
	OwnerGUID        *int64         `json:"owner_guid"`
	Count            int            `json:"count"`
	Durability       int            `json:"durability"`
	Enchantments     map[string]any `json:"enchantments"`
	RandomPropertyID int            `json:"random_property_id"`
}

// CharacterInventory - позиция экземпляра у персонажа.
// Фактическая схема: character_guid, bag_guid, slot, item_guid.
//   slot 0..63     — рюкзак (container=backpack);
//   slot 100..107  — экипировка (container=equipment);
//   bag_guid != NULL — предмет внутри сумки.
type CharacterInventory struct {
	ID            int64  `json:"id"`
	CharacterGUID int64  `json:"character_guid"`
	BagGUID       *int64 `json:"bag_guid"`
	Slot          int    `json:"slot"`
	ItemGUID      int64  `json:"item_guid"`
}

// ---- доступ к stats -------------------------------------------------------

func (t *ItemTemplate) statRaw(key string) (any, bool) {
	if t == nil || t.Stats == nil {
		return nil, false
	}
	v, ok := t.Stats[key]
	return v, ok
}

func (t *ItemTemplate) StatStr(key, def string) string {
	v, ok := t.statRaw(key)
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (t *ItemTemplate) StatInt(key string, def int) int {
	v, ok := t.statRaw(key)
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case string:
		var i int
		if _, err := fmt.Sscan(n, &i); err == nil {
			return i
		}
	}
	return def
}

func (t *ItemTemplate) StatFloat(key string, def float64) float64 {
	v, ok := t.statRaw(key)
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		var f float64
		if _, err := fmt.Sscan(n, &f); err == nil {
			return f
		}
	}
	return def
}

// StatStrings - строковый список из stats (JSON-массив или одиночная строка).
// Нужен для многочастных предметов брони: один логический предмет может
// состоять из нескольких GLB (например, левый и правый наплечники).
func (t *ItemTemplate) StatStrings(key string) []string {
	v, ok := t.statRaw(key)
	if !ok || v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []string:
		return arr
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if arr == "" {
			return nil
		}
		return []string{arr}
	}
	return nil
}

func (t *ItemTemplate) StatBool(key string, def bool) bool {
	v, ok := t.statRaw(key)
	if !ok || v == nil {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case float64:
		return b != 0
	case int:
		return b != 0
	case string:
		return b == "1" || strings.EqualFold(b, "true")
	}
	return def
}

// Type - старый тип предмета (weapon/armor/ammo/junk/...).
func (t *ItemTemplate) Type() string { return t.StatStr("type", "junk") }

// Rarity - старый текстовый ранг; при отсутствии выводится из quality.
func (t *ItemTemplate) Rarity() string {
	if r := t.StatStr("rarity", ""); r != "" {
		return r
	}
	return QualityName(t.Quality)
}

// QualityName - 0..7 -> poor..heirloom.
func QualityName(q int) string {
	switch q {
	case 0:
		return "poor"
	case 1:
		return "common"
	case 2:
		return "uncommon"
	case 3:
		return "rare"
	case 4:
		return "epic"
	case 5:
		return "legendary"
	case 6:
		return "artifact"
	case 7:
		return "heirloom"
	}
	return "common"
}

// ClientDict - шаблон в форме, которую уже понимает Godot-клиент
// (ItemDatabase/InventorySystem). Старые поля сохранены, добавлены entry,
// quality, inventory_type, max_stack, icon_file_data_id, stats.
func (t *ItemTemplate) ClientDict() map[string]any {
	stackable := t.MaxStack > 1
	return map[string]any{
		"id":                   t.Slug,
		"entry":                t.Entry,
		"template_entry":       t.Entry,
		"name":                 t.Name,
		"description":          t.Description,
		"icon":                 t.StatStr("icon", "?"),
		"icon_path":            t.StatStr("icon_path", ""),
		"model_path":           t.StatStr("model_path", ""),
		"models":               t.StatStrings("models"),
		"rig_model":            t.StatStr("rig_model", ""),
		"mesh":                 t.StatStr("mesh", ""),
		"meshes":               t.StatStrings("meshes"),
		"requires_look":        t.StatStr("requires_look", ""),
		"bone":                 t.StatStr("bone", ""),
		"armor_set":            t.StatStr("armor_set", ""),
		"weapon_look":          t.StatStr("weapon_look", ""),
		"type":                 t.Type(),
		"rarity":               t.Rarity(),
		"slot":                 t.StatStr("slot", ""),
		"class_restriction":    t.StatStr("class_restriction", "all"),
		"stackable":            stackable,
		"max_stack":            t.MaxStack,
		"dmg":                  t.StatInt("dmg", 0),
		"armor":                t.StatInt("armor", 0),
		"hp":                   t.StatInt("hp", 0),
		"drop_weight":          t.StatFloat("drop_weight", 0),
		"drop_chance_percent":  t.StatFloat("drop_chance_percent", 0),
		"drop_min":             t.StatInt("drop_min", 1),
		"drop_max":             t.StatInt("drop_max", 1),
		"req_level":            t.RequiredLevel,
		"item_level":           t.ItemLevel,
		"weapon_speed":         t.StatFloat("weapon_speed", 0),
		"quality":              t.Quality,
		"inventory_type":       t.InventoryType,
		"icon_file_data_id":    t.IconFileDataID,
		"display_id":           t.DisplayID,
		"is_soulbound":         t.IsSoulbound,
		"buy_price":            t.BuyPrice,
		"sell_price":           t.SellPrice,
		"container_slots":      t.ContainerSlots,
		"stats":                t.Stats,
	}
}

// ---- конвертация в старый API ---------------------------------------------

// ToItem переводит шаблон в структуру Item (формат GET /api/items).
func (t *ItemTemplate) ToItem() Item {
	if t == nil {
		return Item{}
	}
	return Item{
		ID:                t.Slug,
		Entry:             t.Entry,
		Name:              t.Name,
		Description:       t.Description,
		Icon:              t.StatStr("icon", "?"),
		IconPath:          t.StatStr("icon_path", ""),
		ModelPath:         t.StatStr("model_path", ""),
		Models:            t.StatStrings("models"),
		RigModel:          t.StatStr("rig_model", ""),
		Mesh:              t.StatStr("mesh", ""),
		Meshes:            t.StatStrings("meshes"),
		RequiresLook:      t.StatStr("requires_look", ""),
		Bone:              t.StatStr("bone", ""),
		ArmorSet:          t.StatStr("armor_set", ""),
		WeaponLook:        t.StatStr("weapon_look", ""),
		Type:              t.Type(),
		Rarity:            t.Rarity(),
		Slot:              t.StatStr("slot", ""),
		ClassRestriction:  t.StatStr("class_restriction", "all"),
		Stackable:         t.MaxStack > 1,
		Dmg:               t.StatInt("dmg", 0),
		Armor:             t.StatInt("armor", 0),
		HP:                t.StatInt("hp", 0),
		ReqLevel:          t.RequiredLevel,
		ItemLevel:         t.ItemLevel,
		WeaponSpeed:       t.StatFloat("weapon_speed", 0),
		DropWeight:        t.StatFloat("drop_weight", 0),
		DropChancePercent: t.StatFloat("drop_chance_percent", 0),
		DropMin:           t.StatInt("drop_min", 1),
		DropMax:           t.StatInt("drop_max", 1),
		Quality:           t.Quality,
		InventoryType:     t.InventoryType,
		MaxStack:          t.MaxStack,
		IconFileDataID:    t.IconFileDataID,
		DisplayID:         t.DisplayID,
		IsSoulbound:       t.IsSoulbound,
	}
}

// ToTemplate переводит Item в шаблон (для dev-хранилища/сидов).
func (i *Item) ToTemplate() *ItemTemplate {
	if i == nil {
		return nil
	}
	stats := map[string]any{
		"slug":                 i.ID,
		"icon":                 i.Icon,
		"icon_path":            i.IconPath,
		"model_path":           i.ModelPath,
		"models":               i.Models,
		"rig_model":            i.RigModel,
		"mesh":                 i.Mesh,
		"meshes":               i.Meshes,
		"requires_look":        i.RequiresLook,
		"bone":                 i.Bone,
		"armor_set":            i.ArmorSet,
		"weapon_look":          i.WeaponLook,
		"type":                 i.Type,
		"rarity":               i.Rarity,
		"slot":                 i.Slot,
		"class_restriction":    i.ClassRestriction,
		"stackable":            i.Stackable,
		"dmg":                  i.Dmg,
		"armor":                i.Armor,
		"hp":                   i.HP,
		"weapon_speed":         i.WeaponSpeed,
		"drop_weight":          i.DropWeight,
		"drop_chance_percent":  i.DropChancePercent,
		"drop_min":             i.DropMin,
		"drop_max":             i.DropMax,
	}
	maxStack := i.MaxStack
	if maxStack <= 0 {
		if i.Stackable {
			maxStack = 64
		} else {
			maxStack = 1
		}
	}
	return &ItemTemplate{
		Entry:          i.Entry,
		Slug:           i.ID,
		Name:           i.Name,
		Description:    i.Description,
		Quality:        i.Quality,
		ItemLevel:      i.ItemLevel,
		RequiredLevel:  i.ReqLevel,
		ItemClass:      0,
		ItemSubclass:   0,
		InventoryType:  i.InventoryType,
		MaxStack:       maxStack,
		IconFileDataID: i.IconFileDataID,
		DisplayID:      i.DisplayID,
		IsSoulbound:    i.IsSoulbound,
		Stats:          stats,
	}
}

// ---- каталог в памяти -----------------------------------------------------

// ItemCatalog - кэш шаблонов entry -> ItemTemplate и slug -> ItemTemplate.
// Загружается один раз при старте; экземпляры НЕ кэшируются.
type ItemCatalog struct {
	mu      sync.RWMutex
	byEntry map[int]*ItemTemplate
	bySlug  map[string]*ItemTemplate
}

var itemCatalog = &ItemCatalog{
	byEntry: map[int]*ItemTemplate{},
	bySlug:  map[string]*ItemTemplate{},
}

func (c *ItemCatalog) replace(list []ItemTemplate) {
	byEntry := make(map[int]*ItemTemplate, len(list))
	bySlug := make(map[string]*ItemTemplate, len(list))
	for i := range list {
		t := list[i]
		cp := t
		byEntry[t.Entry] = &cp
		if t.Slug != "" {
			bySlug[t.Slug] = &cp
		}
	}
	c.mu.Lock()
	c.byEntry = byEntry
	c.bySlug = bySlug
	c.mu.Unlock()
}

func (c *ItemCatalog) ByEntry(entry int) (*ItemTemplate, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.byEntry[entry]
	return t, ok
}

func (c *ItemCatalog) BySlug(slug string) (*ItemTemplate, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.bySlug[slug]
	return t, ok
}

func (c *ItemCatalog) All() []ItemTemplate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ItemTemplate, 0, len(c.byEntry))
	for _, t := range c.byEntry {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry < out[j].Entry })
	return out
}

func (c *ItemCatalog) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.byEntry)
}

// reloadItemCatalog наполняет кэш из хранилища (после seedItemTemplates).
func reloadItemCatalog(store Storage) error {
	if store == nil {
		return nil
	}
	list, err := store.ItemTemplates()
	if err != nil {
		return err
	}
	itemCatalog.replace(list)
	return nil
}

// embeddedItemTemplates разбирает встроенный снимок справочника и дополняет
// его набором брони (armor_gear.json).
func embeddedItemTemplates() []ItemTemplate {
	var list []ItemTemplate
	if err := json.Unmarshal(itemTemplatesJSON, &list); err != nil {
		return nil
	}
	for _, blob := range [][]byte{armorGearJSON, armorNativeJSON} {
		var gear []ItemTemplate
		if err := json.Unmarshal(blob, &gear); err != nil {
			continue
		}
		seen := make(map[int]bool, len(list))
		for _, t := range list {
			seen[t.Entry] = true
		}
		for _, t := range gear {
			if !seen[t.Entry] {
				list = append(list, t)
			}
		}
	}
	for i := range list {
		if list[i].MaxStack <= 0 {
			list[i].MaxStack = 1
		}
		if list[i].Stats == nil {
			list[i].Stats = map[string]any{}
		}
	}
	return list
}

// seedItemTemplates наполняет только dev-хранилище (JSON-файл) встроенным
// снимком каталога. В PostgreSQL-режиме шаблоны уже должны быть залиты
// отдельным SQL-файлом server/item_template.sql — сервер их не пишет.
func seedItemTemplates(store Storage) {
	if js, ok := store.(*JSONStore); ok {
		js.loadEmbeddedTemplates()
	}
}

// ---- слоты экипировки -----------------------------------------------------

// EquipmentSlots - канонический порядок слотов клиента (InventorySystem).
// Новые слоты набора брони (arms/legs/belt/trophy) добавлены В КОНЕЦ, чтобы
// не сдвигать индексы существующих: character_inventory.slot = 100 + index.
var EquipmentSlots = []string{
	"armor", "shoulders", "head", "backpack",
	"left_hand", "right_hand", "accessory_1", "accessory_2",
	"arms", "legs", "belt", "trophy",
}

// EquipSlotBase - начало диапазона slot для экипировки в character_inventory.
const EquipSlotBase = 100

// CanonicalEquipSlot приводит старые имена слотов к каноническим.
func CanonicalEquipSlot(slot string) string {
	switch strings.ToLower(strings.TrimSpace(slot)) {
	case "armor", "chest", "feet", "shirt", "wrist":
		return "armor"
	case "legs":
		return "legs"
	case "arms", "hands":
		return "arms"
	case "belt", "waist":
		return "belt"
	case "trophy", "banner":
		return "trophy"
	case "shoulders", "shoulder":
		return "shoulders"
	case "head":
		return "head"
	case "backpack", "back":
		return "backpack"
	case "left_hand", "secondary", "off_hand", "shield":
		return "left_hand"
	case "right_hand", "weapon", "primary", "main_hand", "ranged", "two_hand":
		return "right_hand"
	case "accessory", "accessory_1", "neck", "finger", "trinket", "tabard":
		return "accessory_1"
	case "accessory_2":
		return "accessory_2"
	}
	return ""
}

// EquipSlotIndex - канонический индекс 0..11 (-1 — неизвестный слот).
func EquipSlotIndex(slot string) int {
	c := CanonicalEquipSlot(slot)
	for i, name := range EquipmentSlots {
		if name == c {
			return i
		}
	}
	return -1
}

// EquipSlotName - имя слота по индексу 0..11 ("" — вне диапазона).
func EquipSlotName(index int) string {
	if index < 0 || index >= len(EquipmentSlots) {
		return ""
	}
	return EquipmentSlots[index]
}

// IsEquipSlot - является ли slot (character_inventory) экипировкой.
func IsEquipSlot(slot int) bool {
	return slot >= EquipSlotBase && slot < EquipSlotBase+len(EquipmentSlots)
}

// TemplateAllowedEquipSlots - в какие канонические слоты можно надеть шаблон.
// Использует stats.slot (старое поле), затем inventory_type, затем type.
func TemplateAllowedEquipSlots(t *ItemTemplate) []string {
	if t == nil {
		return nil
	}
	raw := strings.ToLower(strings.TrimSpace(t.StatStr("slot", "")))
	switch raw {
	case "weapon", "primary", "main_hand":
		return []string{"right_hand", "left_hand"}
	case "secondary", "off_hand":
		return []string{"left_hand", "right_hand"}
	case "two_hand":
		return []string{"right_hand"}
	case "":
		// нет явного слота — смотрим inventory_type / тип
	default:
		if c := CanonicalEquipSlot(raw); c != "" {
			return []string{c}
		}
	}
	switch t.InventoryType {
	case 1:
		return []string{"head"}
	case 2, 11, 12:
		return []string{"accessory_1", "accessory_2"}
	case 3:
		return []string{"shoulders"}
	case 5, 6, 7, 8, 9, 10:
		return []string{"armor"}
	case 14, 22:
		return []string{"left_hand", "right_hand"}
	case 15, 17, 21:
		return []string{"right_hand", "left_hand"}
	case 16:
		return []string{"backpack"}
	}
	switch t.Type() {
	case "weapon":
		return []string{"right_hand", "left_hand"}
	case "armor":
		return []string{"armor", "shoulders", "head", "backpack", "accessory_1", "accessory_2"}
	}
	return nil
}

// CanEquipInSlot - можно ли надеть шаблон в указанный канонический слот.
func CanEquipInSlot(t *ItemTemplate, slot string) bool {
	c := CanonicalEquipSlot(slot)
	if c == "" {
		return false
	}
	for _, allowed := range TemplateAllowedEquipSlots(t) {
		if allowed == c {
			return true
		}
	}
	return false
}

// ClassAllowed - проверка class_restriction.
// Допустимые значения: all, класс (tactical/assault/...) или фракция (chaos).
// Для chaos-предметов с restriction "chaos" разрешаем любой класс Хаоса.
func (t *ItemTemplate) ClassAllowed(classID, faction string) bool {
	cr := strings.TrimSpace(t.StatStr("class_restriction", "all"))
	if cr == "" || strings.EqualFold(cr, "all") {
		return true
	}
	for _, part := range strings.Split(cr, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.EqualFold(part, classID) {
			return true
		}
		if faction != "" && strings.EqualFold(part, faction) {
			return true
		}
	}
	return false
}
