// PostgreSQL-реализация справочника предметов и инвентаря персонажа.
// Шаблоны читаются из item_template (+ item_template_alias), конкретные
// стаки/прочность — из item_instance, позиции — из character_inventory.
package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/lib/pq"
)

// isUniqueViolation — нарушение UNIQUE (character_guid, bag_guid, slot) или
// UNIQUE(item_guid) в character_inventory.
func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

// ItemTemplates — все шаблоны предметов с их slug-алиасами.
func (s *PostgresStore) ItemTemplates() ([]ItemTemplate, error) {
	rows, err := s.db.Query(`
		SELECT t.entry,
		       COALESCE(a.slug, t.stats->>'slug', '') AS slug,
		       t.name, COALESCE(t.description, ''),
		       t.quality, t.item_level, t.required_level,
		       t.item_class, t.item_subclass, t.inventory_type,
		       t.max_stack, t.container_slots, t.display_id,
		       t.icon_file_data_id, t.buy_price, t.sell_price,
		       t.is_soulbound, COALESCE(t.stats, '{}'::jsonb)
		FROM item_template t
		LEFT JOIN LATERAL (
			SELECT slug FROM item_template_alias
			WHERE entry = t.entry ORDER BY slug LIMIT 1
		) a ON true
		ORDER BY t.entry`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ItemTemplate{}
	for rows.Next() {
		var (
			t        ItemTemplate
			statsRaw []byte
		)
		if err := rows.Scan(&t.Entry, &t.Slug, &t.Name, &t.Description,
			&t.Quality, &t.ItemLevel, &t.RequiredLevel,
			&t.ItemClass, &t.ItemSubclass, &t.InventoryType,
			&t.MaxStack, &t.ContainerSlots, &t.DisplayID,
			&t.IconFileDataID, &t.BuyPrice, &t.SellPrice,
			&t.IsSoulbound, &statsRaw); err != nil {
			return nil, err
		}
		t.Stats = map[string]any{}
		if len(statsRaw) > 0 {
			_ = json.Unmarshal(statsRaw, &t.Stats)
		}
		if t.MaxStack <= 0 {
			t.MaxStack = 1
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// LoadInventory собирает инвентарь персонажа из item_instance +
// character_inventory; золото/патроны берутся из characters.inventory.
func (s *PostgresStore) LoadInventory(charID int64) (InventoryState, error) {
	var raw string
	var ammoCol int
	err := s.db.QueryRow(`
		SELECT COALESCE(inventory, '{}'), ammo FROM characters WHERE id = $1`,
		charID).Scan(&raw, &ammoCol)
	if errors.Is(err, sql.ErrNoRows) {
		return InventoryState{}, ErrNotFound
	}
	if err != nil {
		return InventoryState{}, err
	}

	st := NewInventoryState(0, ammoCol)
	var meta struct {
		Gold int `json:"gold"`
		Ammo int `json:"ammo"`
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &meta)
	}
	st.Gold = meta.Gold
	if meta.Ammo != 0 {
		st.Ammo = meta.Ammo
	}

	rows, err := s.db.Query(`
		SELECT ci.bag_guid, ci.slot, ii.guid, ii.item_entry,
		       ii.count, ii.durability,
		       COALESCE(a.slug, t.stats->>'slug', '')
		FROM character_inventory ci
		JOIN item_instance ii ON ii.guid = ci.item_guid
		JOIN item_template t ON t.entry = ii.item_entry
		LEFT JOIN LATERAL (
			SELECT slug FROM item_template_alias
			WHERE entry = t.entry ORDER BY slug LIMIT 1
		) a ON true
		WHERE ci.character_guid = $1
		ORDER BY ci.bag_guid NULLS FIRST, ci.slot`, charID)
	if err != nil {
		return InventoryState{}, err
	}
	defer rows.Close()

	type row struct {
		bagGUID    *int64
		slot       int
		guid       int64
		entry      int
		count      int
		durability int
		slug       string
	}
	list := []row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.bagGUID, &r.slot, &r.guid, &r.entry,
			&r.count, &r.durability, &r.slug); err != nil {
			return InventoryState{}, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return InventoryState{}, err
	}
	if len(list) == 0 {
		// Немигрированный персонаж: отдаём старый JSON, первый SyncInventory
		// материализует его в item_instance/character_inventory.
		return ParseLegacyInventoryJSON(raw), nil
	}

	bagSlotByGUID := map[int64]int{}
	for _, r := range list {
		if r.bagGUID == nil && r.slot < EquipSlotBase && r.slot < BagSize {
			bagSlotByGUID[r.guid] = r.slot
		}
	}
	nextFreeBag := func() int {
		for i := 0; i < BagSize; i++ {
			if st.Bags[i] == nil {
				return i
			}
		}
		return -1
	}
	for _, r := range list {
		it := &InventoryItem{
			InstanceID:    r.guid,
			TemplateEntry: r.entry,
			Slug:          r.slug,
			Count:         r.count,
			Durability:    r.durability,
		}
		if t, ok := itemCatalog.ByEntry(r.entry); ok {
			it.FillFromTemplate(t)
		} else if t, ok := itemCatalog.BySlug(r.slug); ok {
			it.FillFromTemplate(t)
		}
		if r.bagGUID != nil {
			// Предмет внутри сумки: клиентская модель знает только основной
			// рюкзак, поэтому кладём в свободный слот рюкзака.
			if idx := nextFreeBag(); idx >= 0 {
				it.Container = "backpack"
				it.SlotIndex = idx
				st.Bags[idx] = it
			} else {
				log.Printf("inventory: char #%d: нет места для предмета из сумки guid=%d", charID, r.guid)
			}
			continue
		}
		if IsEquipSlot(r.slot) {
			slot := EquipSlotName(r.slot - EquipSlotBase)
			if slot != "" && st.Equipped[slot] == nil {
				it.Container = "equipment"
				it.SlotIndex = EquipSlotIndex(slot)
				it.IsEquipped = true
				it.Count = 1
				st.Equipped[slot] = it
				continue
			}
		}
		idx := r.slot
		if idx < 0 || idx >= BagSize || st.Bags[idx] != nil {
			idx = nextFreeBag()
		}
		if idx < 0 {
			log.Printf("inventory: char #%d: рюкзак переполнен, предмет guid=%d пропущен", charID, r.guid)
			continue
		}
		it.Container = "backpack"
		it.SlotIndex = idx
		st.Bags[idx] = it
	}
	return st, nil
}

// SyncInventory сверяет снимок клиента с БД в одной транзакции.
func (s *PostgresStore) SyncInventory(charID int64, state InventoryState, classID, faction string) (InventoryState, error) {
	if err := state.Validate(classID, faction); err != nil {
		return InventoryState{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return InventoryState{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	var ammoCol int
	err = tx.QueryRow(`
		SELECT COALESCE(inventory, '{}'), ammo FROM characters
		WHERE id = $1 FOR UPDATE`, charID).Scan(&raw, &ammoCol)
	if errors.Is(err, sql.ErrNoRows) {
		return InventoryState{}, ErrNotFound
	}
	if err != nil {
		return InventoryState{}, err
	}

	type owned struct {
		entry int
	}
	ownedMap := map[int64]owned{}
	rows, err := tx.Query(`
		SELECT guid, item_entry FROM item_instance WHERE owner_guid = $1`, charID)
	if err != nil {
		return InventoryState{}, err
	}
	for rows.Next() {
		var guid int64
		var entry int
		if err := rows.Scan(&guid, &entry); err != nil {
			rows.Close()
			return InventoryState{}, err
		}
		ownedMap[guid] = owned{entry: entry}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return InventoryState{}, err
	}

	kept := map[int64]bool{}
	type placement struct {
		guid int64
		slot int
	}
	placements := make([]placement, 0, BagSize)

	place := func(it *InventoryItem, slot int) error {
		t, ok := it.ResolveTemplate()
		if !ok {
			return fmt.Errorf("%w: unknown template %q/%d", ErrInventoryItem, it.Slug, it.TemplateEntry)
		}
		it.FillFromTemplate(t)
		guid := it.InstanceID
		if guid > 0 {
			if o, exists := ownedMap[guid]; exists && o.entry == t.Entry {
				if _, err := tx.Exec(`
					UPDATE item_instance
					SET count = $2, durability = $3, updated_at = now()
					WHERE guid = $1 AND owner_guid = $4`,
					guid, it.Count, it.Durability, charID); err != nil {
					return err
				}
				kept[guid] = true
			} else {
				// Чужой/устаревший instance_id: не переиспользуем, создаём новый.
				log.Printf("inventory: char #%d: instance %d не принадлежит персонажу, создаю новый", charID, guid)
				guid = 0
			}
		}
		if guid == 0 {
			if err := tx.QueryRow(`
				INSERT INTO item_instance (item_entry, owner_guid, count, durability)
				VALUES ($1, $2, $3, $4) RETURNING guid`,
				t.Entry, charID, it.Count, it.Durability).Scan(&guid); err != nil {
				return err
			}
			kept[guid] = true
		}
		it.InstanceID = guid
		placements = append(placements, placement{guid: guid, slot: slot})
		return nil
	}

	for i, it := range state.Bags {
		if it == nil {
			continue
		}
		if err := place(it, i); err != nil {
			return InventoryState{}, err
		}
	}
	for slot, it := range state.Equipped {
		if it == nil {
			continue
		}
		idx := EquipSlotIndex(slot)
		if idx < 0 {
			return InventoryState{}, fmt.Errorf("%w: %s", ErrInventoryEquip, slot)
		}
		if err := place(it, EquipSlotBase+idx); err != nil {
			return InventoryState{}, err
		}
	}

	if _, err := tx.Exec(`
		DELETE FROM character_inventory WHERE character_guid = $1`, charID); err != nil {
		return InventoryState{}, err
	}
	for _, p := range placements {
		if _, err := tx.Exec(`
			INSERT INTO character_inventory (character_guid, bag_guid, slot, item_guid)
			VALUES ($1, NULL, $2, $3)`, charID, p.slot, p.guid); err != nil {
			if isUniqueViolation(err) {
				return InventoryState{}, fmt.Errorf("%w: slot=%d item=%d", ErrInventorySlot, p.slot, p.guid)
			}
			return InventoryState{}, err
		}
	}
	for guid := range ownedMap {
		if kept[guid] {
			continue
		}
		if _, err := tx.Exec(`
			DELETE FROM item_instance WHERE guid = $1 AND owner_guid = $2`,
			guid, charID); err != nil {
			return InventoryState{}, err
		}
	}

	meta, err := json.Marshal(map[string]any{"gold": state.Gold, "ammo": state.Ammo})
	if err != nil {
		return InventoryState{}, err
	}
	if _, err := tx.Exec(`
		UPDATE characters SET inventory = $2, ammo = $3 WHERE id = $1`,
		charID, string(meta), state.Ammo); err != nil {
		return InventoryState{}, err
	}

	if err := tx.Commit(); err != nil {
		return InventoryState{}, err
	}
	return state, nil
}
