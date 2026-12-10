// WebSocket-обработчики инвентаря. Все мутации идут через
// item_instance/character_inventory (Storage.SyncInventory), а не через
// legacy-JSON characters.inventory.
package main

import (
	"encoding/json"
	"errors"
	"log"
)

// inventoryMsgData собирает полезную нагрузку сообщения из Data/Fx.Data.
func inventoryMsgData(msg Message) map[string]any {
	out := map[string]any{}
	parse := func(raw string) {
		if raw == "" {
			return
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(raw), &d); err == nil {
			for k, v := range d {
				out[k] = v
			}
		}
	}
	parse(msg.Data)
	if msg.Fx != nil {
		parse(msg.Fx.Data)
	}
	return out
}

// inventoryItemKey - идентификатор экземпляра: instance_id приоритетнее slug.
func inventoryItemKey(d map[string]any) (int64, string) {
	id := int64(intOf(d["instance_id"]))
	if id == 0 {
		id = int64(intOf(d["item_instance_id"]))
	}
	slug := strOf(d["item_id"])
	if slug == "" {
		slug = strOf(d["id"])
	}
	return id, slug
}

// findBagItem ищет предмет в рюкзаке по instance_id (приоритет) или slug.
func findBagItem(st *InventoryState, instanceID int64, slug string) int {
	for i, it := range st.Bags {
		if it == nil {
			continue
		}
		if instanceID > 0 {
			if it.InstanceID == instanceID {
				return i
			}
			continue
		}
		if slug != "" && it.Slug == slug {
			return i
		}
	}
	return -1
}

// putInFreeBag кладёт предмет в первый свободный слот рюкзака.
func putInFreeBag(st *InventoryState, it *InventoryItem) bool {
	if it == nil {
		return false
	}
	for i := 0; i < BagSize; i++ {
		if st.Bags[i] == nil {
			it.Container = "backpack"
			it.SlotIndex = i
			it.IsEquipped = false
			st.Bags[i] = it
			return true
		}
	}
	return false
}

// loadInventoryForClient загружает персонажа и его инвентарь.
func loadInventoryForClient(c *Client) (*Character, InventoryState, error) {
	ch, err := c.hub.store.GetCharacter(c.accountID)
	if err != nil {
		return nil, InventoryState{}, err
	}
	st, err := c.hub.store.LoadInventory(c.accountID)
	if err != nil {
		return nil, InventoryState{}, err
	}
	return ch, st, nil
}

// saveInventoryForClient синхронизирует снимок и обновляет кэш экипировки.
func saveInventoryForClient(c *Client, ch *Character, st InventoryState) (InventoryState, error) {
	saved, err := c.hub.store.SyncInventory(c.accountID, st, ch.ClassID, ch.Faction)
	if err != nil {
		return InventoryState{}, err
	}
	c.mu.Lock()
	c.charEquipped = saved.EquippedSlugs()
	c.mu.Unlock()
	if c.hub != nil {
		c.hub.setEquippedForCharacter(c.accountID, saved.LegacyJSON())
	}
	return saved, nil
}

// inventoryErrorText переводит ошибку хранилища в текст для клиента.
func inventoryErrorText(err error) string {
	switch {
	case errors.Is(err, ErrInventorySlot):
		return "inventory slot occupied or invalid"
	case errors.Is(err, ErrInventoryStack):
		return "stack limit exceeded"
	case errors.Is(err, ErrInventoryEquip):
		return "item cannot be equipped in this slot"
	case errors.Is(err, ErrInventoryItem):
		return "item instance not found"
	case errors.Is(err, ErrNotFound):
		return "character not found"
	}
	return err.Error()
}

func handleEquipItem(c *Client, msg Message) {
	if c.accountID == 0 || c.hub == nil || c.hub.store == nil {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "not authenticated"}
		return
	}
	d := inventoryMsgData(msg)
	instanceID, slug := inventoryItemKey(d)
	slot := CanonicalEquipSlot(strOf(d["slot"]))
	if slot == "" && msg.ID != "" {
		slot = CanonicalEquipSlot(msg.ID)
	}
	if instanceID == 0 && slug == "" {
		if msg.ID != "" && slot == "" {
			slug = msg.ID
		}
	}
	if slot == "" || (instanceID == 0 && slug == "") {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "missing slot or item_id"}
		return
	}

	ch, st, err := loadInventoryForClient(c)
	if err != nil {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	idx := findBagItem(&st, instanceID, slug)
	if idx < 0 {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "item not in bag"}
		return
	}
	it := st.Bags[idx]
	t, ok := it.ResolveTemplate()
	if !ok {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "item not in catalog"}
		return
	}
	if !t.ClassAllowed(ch.ClassID, ch.Faction) {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "class restriction"}
		return
	}
	if !CanEquipInSlot(t, slot) {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: "slot mismatch"}
		return
	}

	// Отделяем один экземпляр из стака.
	equippedItem := it
	if it.Count > 1 {
		it.Count--
		cp := *it
		cp.InstanceID = 0
		cp.Count = 1
		equippedItem = &cp
	} else {
		st.Bags[idx] = nil
	}
	// Освобождаем целевой слот: старый предмет уходит в рюкзак.
	if old := st.Equipped[slot]; old != nil {
		if !putInFreeBag(&st, old) {
			c.send <- Message{Type: "equip_item_result", OK: false, Error: "bag is full"}
			return
		}
	}
	equippedItem.Container = "equipment"
	equippedItem.SlotIndex = EquipSlotIndex(slot)
	equippedItem.IsEquipped = true
	equippedItem.Count = 1
	st.Equipped[slot] = equippedItem

	saved, err := saveInventoryForClient(c, ch, st)
	if err != nil {
		c.send <- Message{Type: "equip_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	c.send <- Message{Type: "equip_item_result", OK: true, ID: equippedItem.Slug,
		Data: saved.LegacyJSON()}
	log.Printf("equip_item: account #%d equipped %s in slot %s", c.accountID, equippedItem.Slug, slot)
}

func handleUnequipItem(c *Client, msg Message) {
	if c.accountID == 0 || c.hub == nil || c.hub.store == nil {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: "not authenticated"}
		return
	}
	d := inventoryMsgData(msg)
	slot := CanonicalEquipSlot(strOf(d["slot"]))
	if slot == "" {
		slot = CanonicalEquipSlot(msg.ID)
	}
	if slot == "" {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: "missing slot"}
		return
	}
	ch, st, err := loadInventoryForClient(c)
	if err != nil {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	it := st.Equipped[slot]
	if it == nil {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: "slot empty"}
		return
	}
	delete(st.Equipped, slot)
	if !putInFreeBag(&st, it) {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: "bag is full"}
		return
	}
	saved, err := saveInventoryForClient(c, ch, st)
	if err != nil {
		c.send <- Message{Type: "unequip_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	c.send <- Message{Type: "unequip_item_result", OK: true, ID: it.Slug,
		Data: saved.LegacyJSON()}
	log.Printf("unequip_item: account #%d unequipped %s from slot %s", c.accountID, it.Slug, slot)
}

func handleDeleteItem(c *Client, msg Message) {
	if c.accountID == 0 || c.hub == nil || c.hub.store == nil {
		c.send <- Message{Type: "delete_item_result", OK: false, Error: "not authenticated"}
		return
	}
	d := inventoryMsgData(msg)
	instanceID, slug := inventoryItemKey(d)
	if instanceID == 0 && slug == "" {
		slug = msg.ID
	}
	if instanceID == 0 && slug == "" {
		c.send <- Message{Type: "delete_item_result", OK: false, Error: "missing item_id"}
		return
	}
	ch, st, err := loadInventoryForClient(c)
	if err != nil {
		c.send <- Message{Type: "delete_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	idx := findBagItem(&st, instanceID, slug)
	if idx < 0 {
		c.send <- Message{Type: "delete_item_result", OK: false, Error: "item not in bag"}
		return
	}
	it := st.Bags[idx]
	deletedSlug := it.Slug
	if it.Count > 1 {
		it.Count--
	} else {
		st.Bags[idx] = nil
	}
	saved, err := saveInventoryForClient(c, ch, st)
	if err != nil {
		c.send <- Message{Type: "delete_item_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	c.send <- Message{Type: "delete_item_result", OK: true, ID: deletedSlug,
		Data: saved.LegacyJSON()}
	log.Printf("delete_item: account #%d deleted %s", c.accountID, deletedSlug)
}

func handleReloadWeapon(c *Client, msg Message) {
	if c.accountID == 0 || c.hub == nil || c.hub.store == nil {
		c.send <- Message{Type: "reload_weapon_result", OK: false, Error: "not authenticated"}
		return
	}
	ch, st, err := loadInventoryForClient(c)
	if err != nil {
		c.send <- Message{Type: "reload_weapon_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	weaponSlot := ""
	var weapon *InventoryItem
	for _, slot := range []string{"right_hand", "left_hand"} {
		if it := st.Equipped[slot]; it != nil {
			if t, ok := it.ResolveTemplate(); ok && t.Type() == "weapon" {
				weaponSlot, weapon = slot, it
				break
			}
		}
	}
	if weapon == nil {
		c.send <- Message{Type: "reload_weapon_result", OK: false, Error: "no weapon equipped"}
		return
	}
	if st.Ammo > 0 {
		st.Ammo--
	}
	saved, err := saveInventoryForClient(c, ch, st)
	if err != nil {
		c.send <- Message{Type: "reload_weapon_result", OK: false, Error: inventoryErrorText(err)}
		return
	}
	c.send <- Message{Type: "reload_weapon_result", OK: true, ID: weapon.Slug,
		Data: saved.LegacyJSON()}
	log.Printf("reload_weapon: account #%d reloaded %s (%s), ammo=%d",
		c.accountID, weapon.Slug, weaponSlot, saved.Ammo)
}
