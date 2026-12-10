// JSON-хранилище (dev-режим без PostgreSQL): справочник и инвентарь
// эмулируются в памяти и сохраняются в файл. Формат инвентаря совпадает
// с клиентским снимком (bags/equipped/equipped_instances), чтобы код
// инвентаря был общим для обоих хранилищ.
package main

import (
	"sort"
	"strings"
)

// ensureTemplatesLocked переносит legacy ItemRows в TemplateRows.
// Вызывается под s.mu.
func (s *JSONStore) ensureTemplatesLocked() {
	if len(s.TemplateRows) > 0 || len(s.ItemRows) == 0 {
		return
	}
	sort.SliceStable(s.ItemRows, func(i, j int) bool {
		return s.ItemRows[i].ID < s.ItemRows[j].ID
	})
	for i := range s.ItemRows {
		t := s.ItemRows[i].ToTemplate()
		if t.Entry <= 0 {
			t.Entry = 1000001 + i
		}
		s.TemplateRows = append(s.TemplateRows, *t)
	}
	s.ItemRows = nil
}

// ItemTemplates — копия справочника.
func (s *JSONStore) ItemTemplates() ([]ItemTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTemplatesLocked()
	out := make([]ItemTemplate, len(s.TemplateRows))
	copy(out, s.TemplateRows)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Entry < out[j].Entry })
	return out, nil
}

// loadEmbeddedTemplates загружает встроенный справочник в dev-хранилище.
// Используется только при работе без PostgreSQL; в БД данные приходят из SQL.
func (s *JSONStore) loadEmbeddedTemplates() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTemplatesLocked()
	if len(s.TemplateRows) > 0 {
		return
	}
	for _, t := range embeddedItemTemplates() {
		if t.MaxStack <= 0 {
			t.MaxStack = 1
		}
		if t.Stats == nil {
			t.Stats = map[string]any{}
		}
		if t.Slug != "" {
			t.Stats["slug"] = t.Slug
		}
		s.TemplateRows = append(s.TemplateRows, t)
	}
}

// LoadInventory читает инвентарь персонажа из JSON-файла.
func (s *JSONStore) LoadInventory(charID int64) (InventoryState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTemplatesLocked()

	for i := range s.Characters {
		if s.Characters[i].ID != charID {
			continue
		}
		st := ParseLegacyInventoryJSON(s.Characters[i].Inventory)
		if s.assignInstanceIDsLocked(&st) {
			s.Characters[i].Inventory = st.LegacyJSON()
			_ = s.persist()
		}
		return st, nil
	}
	return InventoryState{}, ErrNotFound
}

// SyncInventory проверяет снимок и сохраняет его в JSON-файл.
func (s *JSONStore) SyncInventory(charID int64, state InventoryState, classID, faction string) (InventoryState, error) {
	// В dev-режиме каталог может ещё не быть загружен (например, тест
	// создаёт персонажа напрямую через API). Подгружаем встроенный справочник.
	if itemCatalog.Len() == 0 {
		seedItemTemplates(s)
		_ = reloadItemCatalog(s)
	}
	if err := state.Validate(classID, faction); err != nil {
		return InventoryState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureTemplatesLocked()

	for i := range s.Characters {
		if s.Characters[i].ID != charID {
			continue
		}
		s.assignInstanceIDsLocked(&state)
		s.Characters[i].Inventory = state.LegacyJSON()
		s.Characters[i].Ammo = state.Ammo
		if err := s.persist(); err != nil {
			return InventoryState{}, err
		}
		return state, nil
	}
	return InventoryState{}, ErrNotFound
}

// assignInstanceIDsLocked выдаёт синтетические instance_id предметам,
// у которых их ещё нет. Возвращает true, если что-то изменилось.
func (s *JSONStore) assignInstanceIDsLocked(st *InventoryState) bool {
	if s.NextInstanceID <= 0 {
		s.NextInstanceID = 1
	}
	changed := false
	next := func() int64 {
		id := s.NextInstanceID
		s.NextInstanceID++
		changed = true
		return id
	}
	for _, it := range st.Bags {
		if it != nil && it.InstanceID <= 0 {
			it.InstanceID = next()
		}
	}
	for _, it := range st.Equipped {
		if it != nil && it.InstanceID <= 0 {
			it.InstanceID = next()
		}
	}
	return changed
}

// jsonItemTypeAllowed — небольшой помощник для логов/тестов.
func jsonItemTypeAllowed(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", "junk", "material", "misc", "weapon", "armor", "ammo", "consumable":
		return true
	}
	return false
}
