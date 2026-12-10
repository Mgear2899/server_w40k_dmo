// Состояние инвентаря персонажа в терминах item_instance/character_inventory.
// Клиент присылает снимок (PUT /api/inventory), сервер сверяет его с БД и
// возвращает каноническое состояние с реальными instance_id.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrInventorySlot - занятый/некорректный слот.
var ErrInventorySlot = errors.New("inventory slot occupied or invalid")

// ErrInventoryItem - экземпляр не найден или принадлежит другому персонажу.
var ErrInventoryItem = errors.New("inventory item not found or not owned")

// ErrInventoryEquip - предмет нельзя надеть в этот слот / запрещён классом.
var ErrInventoryEquip = errors.New("item cannot be equipped in this slot")

// ErrInventoryStack - превышен max_stack.
var ErrInventoryStack = errors.New("stack limit exceeded")

// BagSize - размер рюкзака в клиенте (InventorySystem.BAG_SIZE).
const BagSize = 16

// InventoryItem - экземпляр в API-ответе.
type InventoryItem struct {
	InstanceID    int64  `json:"instance_id"`
	TemplateEntry int    `json:"template_entry"`
	Slug          string `json:"id"`
	Name          string `json:"name,omitempty"`
	Count         int    `json:"count"`
	Durability    int    `json:"durability"`
	DurabilityMax int    `json:"durability_max"`
	Container     string `json:"container"`
	SlotIndex     int    `json:"slot_index"`
	IsEquipped    bool   `json:"is_equipped"`
	Bound         bool   `json:"bound"`
}

// InventoryState - полный снимок инвентаря.
type InventoryState struct {
	Gold     int                       `json:"gold"`
	Ammo     int                       `json:"ammo"`
	Bags     []*InventoryItem          `json:"bags"`
	Equipped map[string]*InventoryItem `json:"equipped"`
}

// NewInventoryState - пустой рюкзак на BagSize слотов.
func NewInventoryState(gold, ammo int) InventoryState {
	st := InventoryState{
		Gold:     gold,
		Ammo:     ammo,
		Bags:     make([]*InventoryItem, BagSize),
		Equipped: map[string]*InventoryItem{},
	}
	return st
}

// Normalize приводит снимок к предсказуемому виду.
func (s *InventoryState) Normalize() {
	if s.Gold < 0 {
		s.Gold = 0
	}
	if s.Ammo < 0 {
		s.Ammo = 0
	}
	if len(s.Bags) < BagSize {
		s.Bags = append(s.Bags, make([]*InventoryItem, BagSize-len(s.Bags))...)
	}
	if len(s.Bags) > BagSize {
		s.Bags = s.Bags[:BagSize]
	}
	for i, it := range s.Bags {
		if it == nil {
			continue
		}
		it.Container = "backpack"
		it.SlotIndex = i
		it.IsEquipped = false
		if it.Count <= 0 {
			it.Count = 1
		}
	}
	if s.Equipped == nil {
		s.Equipped = map[string]*InventoryItem{}
	}
	for rawSlot, it := range s.Equipped {
		if it == nil {
			delete(s.Equipped, rawSlot)
			continue
		}
		slot := CanonicalEquipSlot(rawSlot)
		if slot == "" {
			delete(s.Equipped, rawSlot)
			continue
		}
		if slot != rawSlot {
			delete(s.Equipped, rawSlot)
		}
		it.Container = "equipment"
		it.SlotIndex = EquipSlotIndex(slot)
		it.IsEquipped = true
		it.Count = 1
		s.Equipped[slot] = it
	}
}

// EquippedSlugs - slot -> старый строковый id (для charEquipped/бродкаста).
func (s *InventoryState) EquippedSlugs() map[string]string {
	out := map[string]string{}
	for slot, it := range s.Equipped {
		if it != nil && it.Slug != "" {
			out[slot] = it.Slug
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolveTemplate - шаблон для элемента снимка (entry или slug).
func (it *InventoryItem) ResolveTemplate() (*ItemTemplate, bool) {
	if it == nil {
		return nil, false
	}
	if it.TemplateEntry > 0 {
		if t, ok := itemCatalog.ByEntry(it.TemplateEntry); ok {
			return t, true
		}
	}
	if it.Slug != "" {
		if t, ok := itemCatalog.BySlug(it.Slug); ok {
			return t, true
		}
	}
	return nil, false
}

// FillFromTemplate проставляет entry/slug/name/durability_max.
func (it *InventoryItem) FillFromTemplate(t *ItemTemplate) {
	if it == nil || t == nil {
		return
	}
	it.TemplateEntry = t.Entry
	it.Slug = t.Slug
	it.Name = t.Name
	it.DurabilityMax = t.StatInt("durability_max", 0)
	if it.DurabilityMax > 0 && it.Durability <= 0 {
		it.Durability = it.DurabilityMax
	}
}

// Validate проверяет снимок: стаки, слоты, экипировку и класс.
func (s *InventoryState) Validate(classID, faction string) error {
	s.Normalize()
	seen := map[string]bool{}
	for i, it := range s.Bags {
		if it == nil {
			continue
		}
		t, ok := it.ResolveTemplate()
		if !ok {
			return fmt.Errorf("bag slot %d: unknown item %q/%d", i, it.Slug, it.TemplateEntry)
		}
		it.FillFromTemplate(t)
		if it.Count < 1 {
			it.Count = 1
		}
		if it.Count > t.MaxStack {
			return fmt.Errorf("%w: %s x%d > %d", ErrInventoryStack, t.Slug, it.Count, t.MaxStack)
		}
		key := fmt.Sprintf("backpack/%d", i)
		if seen[key] {
			return ErrInventorySlot
		}
		seen[key] = true
	}
	for slot, it := range s.Equipped {
		t, ok := it.ResolveTemplate()
		if !ok {
			return fmt.Errorf("equipment %s: unknown item %q/%d", slot, it.Slug, it.TemplateEntry)
		}
		it.FillFromTemplate(t)
		if !t.ClassAllowed(classID, faction) {
			return fmt.Errorf("%w: class restriction %s", ErrInventoryEquip, t.Slug)
		}
		if !CanEquipInSlot(t, slot) {
			return fmt.Errorf("%w: %s -> %s", ErrInventoryEquip, t.Slug, slot)
		}
		key := "equipment/" + slot
		if seen[key] {
			return ErrInventorySlot
		}
		seen[key] = true
	}
	return nil
}

// ParseLegacyInventoryJSON разбирает снимок инвентаря:
// {"gold":..,"ammo":..,"bags":[{id,count,instance_id}|null],
//  "equipped":{slot:id|{id,instance_id}},"equipped_instances":{slot:id}}.
// Понимает и старый формат characters.inventory, и новый снимок клиента.
func ParseLegacyInventoryJSON(raw string) InventoryState {
	st := NewInventoryState(0, 0)
	if strings.TrimSpace(raw) == "" || raw == "{}" {
		return st
	}
	var doc struct {
		Gold              int            `json:"gold"`
		Ammo              int            `json:"ammo"`
		Bags              []any          `json:"bags"`
		Equipped          map[string]any `json:"equipped"`
		EquippedInstances map[string]any `json:"equipped_instances"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return st
	}
	st.Gold = doc.Gold
	st.Ammo = doc.Ammo
	for i, rawItem := range doc.Bags {
		if i >= BagSize || rawItem == nil {
			continue
		}
		slot, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		slug := strOf(slot["id"])
		if slug == "" {
			continue
		}
		it := &InventoryItem{
			Slug:          slug,
			TemplateEntry: intOf(slot["template_entry"]),
			InstanceID:    int64(intOf(slot["instance_id"])),
			Count:         maxInt(1, intOf(slot["count"])),
			Durability:    intOf(slot["durability"]),
			Container:     "backpack",
			SlotIndex:     i,
		}
		if t, ok := it.ResolveTemplate(); ok {
			it.FillFromTemplate(t)
		}
		st.Bags[i] = it
	}
	for rawSlot, rawVal := range doc.Equipped {
		slug := ""
		instanceID := int64(0)
		templateEntry := 0
		durability := 0
		switch v := rawVal.(type) {
		case string:
			slug = v
		case map[string]any:
			slug = strOf(v["id"])
			instanceID = int64(intOf(v["instance_id"]))
			templateEntry = intOf(v["template_entry"])
			durability = intOf(v["durability"])
		}
		if instanceID == 0 && doc.EquippedInstances != nil {
			instanceID = int64(intOf(doc.EquippedInstances[rawSlot]))
		}
		slot := CanonicalEquipSlot(rawSlot)
		if slug == "" || slot == "" {
			continue
		}
		it := &InventoryItem{
			Slug:          slug,
			TemplateEntry: templateEntry,
			InstanceID:    instanceID,
			Count:         1,
			Durability:    durability,
			Container:     "equipment",
			SlotIndex:     EquipSlotIndex(slot),
			IsEquipped:    true,
		}
		if t, ok := it.ResolveTemplate(); ok {
			it.FillFromTemplate(t)
		}
		st.Equipped[slot] = it
	}
	return st
}

// ClientDict - снимок в форме, понятной Godot-клиенту. equipped остаётся
// строковым (slug) для обратной совместимости, а instance_id едет отдельной
// картой equipped_instances.
func (s InventoryState) ClientDict() map[string]any {
	s.Normalize()
	bags := make([]any, BagSize)
	for i, it := range s.Bags {
		if it == nil {
			bags[i] = nil
			continue
		}
		bags[i] = map[string]any{
			"id":             it.Slug,
			"count":          it.Count,
			"instance_id":    it.InstanceID,
			"template_entry": it.TemplateEntry,
			"durability":     it.Durability,
		}
	}
	equipped := map[string]any{}
	equippedIDs := map[string]any{}
	for slot, it := range s.Equipped {
		if it == nil {
			continue
		}
		equipped[slot] = it.Slug
		equippedIDs[slot] = it.InstanceID
	}
	return map[string]any{
		"gold":               s.Gold,
		"ammo":               s.Ammo,
		"bags":               bags,
		"equipped":           equipped,
		"equipped_instances": equippedIDs,
	}
}

// LegacyJSON - ClientDict в виде JSON-строки.
func (s *InventoryState) LegacyJSON() string {
	raw, err := json.Marshal(s.ClientDict())
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// SortedEquipSlots - стабильный порядок слотов (для логов/тестов).
func SortedEquipSlots(m map[string]*InventoryItem) []string {
	out := make([]string, 0, len(m))
	for slot := range m {
		out = append(out, slot)
	}
	sort.Strings(out)
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
