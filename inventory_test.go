// Юнит-тесты серверного инвентаря (item_instance + character_inventory):
// синхронизация снимка клиента, чтение канонического состояния и payload.
//
// Запуск: cd server && go test ./...
package main

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func newTestStore(t *testing.T) *JSONStore {
	t.Helper()
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatalf("хранилище: %v", err)
	}
	seedItemTemplates(store)
	if err := reloadItemCatalog(store); err != nil {
		t.Fatalf("каталог: %v", err)
	}
	return store
}

func newTestCharacter(t *testing.T, store *JSONStore, name string) int64 {
	t.Helper()
	id, err := store.CreateAccount("acc_"+name, "hash")
	if err != nil {
		t.Fatalf("аккаунт: %v", err)
	}
	if err := store.CreateCharacter(&Character{
		AccountID: id, Name: name, Faction: "sm", ClassID: "tactical",
		Talents: "{}", Quests: "{}", Inventory: "{}",
	}); err != nil {
		t.Fatalf("персонаж: %v", err)
	}
	chars, err := store.ListCharacters(id)
	if err != nil || len(chars) != 1 {
		t.Fatalf("ListCharacters: %v (%d)", err, len(chars))
	}
	return chars[0].ID
}

// TestInventoryRoundtrip — снимок клиента сохраняется и читается обратно;
// экземпляры получают стабильные instance_id, стаки и слоты не теряются.
func TestInventoryRoundtrip(t *testing.T) {
	store := newTestStore(t)
	charID := newTestCharacter(t, store, "Тест")

	inv := `{"gold":269,"ammo":7,"bags":[{"id":"bolter_gun","count":1},null,{"id":"bolt_ammo","count":12}],"equipped":{"weapon":"chainsword"}}`
	st := ParseLegacyInventoryJSON(inv)
	saved, err := store.SyncInventory(charID, st, "tactical", "sm")
	if err != nil {
		t.Fatalf("SyncInventory: %v", err)
	}
	if saved.Gold != 269 || saved.Ammo != 7 {
		t.Errorf("валюта: gold=%d ammo=%d", saved.Gold, saved.Ammo)
	}
	if saved.Bags[0] == nil || saved.Bags[2] == nil {
		t.Fatalf("сумки потерялись: %+v", saved.Bags)
	}
	if saved.Bags[0].InstanceID <= 0 || saved.Bags[2].InstanceID <= 0 {
		t.Errorf("instance_id не выдан: %+v / %+v", saved.Bags[0], saved.Bags[2])
	}
	eq := saved.Equipped["right_hand"]
	if eq == nil || eq.Slug != "chainsword" || eq.InstanceID <= 0 {
		t.Errorf("экипировка: %+v", saved.Equipped)
	}

	loaded, err := store.LoadInventory(charID)
	if err != nil {
		t.Fatalf("LoadInventory: %v", err)
	}
	if loaded.Gold != 269 || loaded.Ammo != 7 {
		t.Errorf("после чтения: gold=%d ammo=%d", loaded.Gold, loaded.Ammo)
	}
	if loaded.Bags[0] == nil || loaded.Bags[0].Slug != "bolter_gun" {
		t.Errorf("сумка после чтения: %+v", loaded.Bags[0])
	}
	if loaded.Bags[0].InstanceID != saved.Bags[0].InstanceID {
		t.Errorf("instance_id нестабилен: %d != %d", loaded.Bags[0].InstanceID, saved.Bags[0].InstanceID)
	}
	if loaded.Equipped["right_hand"] == nil || loaded.Equipped["right_hand"].Slug != "chainsword" {
		t.Errorf("экипировка после чтения: %+v", loaded.Equipped)
	}

	// Повторный синк с теми же instance_id не создаёт дубликаты.
	again, err := store.SyncInventory(charID, loaded, "tactical", "sm")
	if err != nil {
		t.Fatalf("повторный SyncInventory: %v", err)
	}
	if again.Bags[0].InstanceID != saved.Bags[0].InstanceID {
		t.Errorf("дубликат экземпляра: %d != %d", again.Bags[0].InstanceID, saved.Bags[0].InstanceID)
	}

	// Пустой инвентарь — легален, предметы удаляются.
	empty := NewInventoryState(0, 0)
	if _, err := store.SyncInventory(charID, empty, "tactical", "sm"); err != nil {
		t.Fatalf("пустой инвентарь: %v", err)
	}
	ch, _ := store.GetCharacter(charID)
	var got map[string]any
	if err := json.Unmarshal([]byte(ch.Inventory), &got); err != nil {
		t.Fatalf("инвентарь не JSON: %v", err)
	}
	if intOf(got["gold"]) != 0 {
		t.Errorf("пустой инвентарь: gold=%v", got["gold"])
	}

	// Неизвестный персонаж — ErrNotFound.
	if _, err := store.SyncInventory(9999, st, "tactical", "sm"); err != ErrNotFound {
		t.Errorf("чужой персонаж: %v, хотели ErrNotFound", err)
	}
}

// TestInventoryStackLimit — превышение max_stack отклоняется.
func TestInventoryStackLimit(t *testing.T) {
	store := newTestStore(t)
	charID := newTestCharacter(t, store, "Стак")
	// chainsword_sm не стакается (max_stack = 1).
	st := NewInventoryState(0, 0)
	st.Bags[0] = &InventoryItem{Slug: "chainsword_sm", Count: 5}
	if _, err := store.SyncInventory(charID, st, "tactical", "sm"); !errors.Is(err, ErrInventoryStack) {
		t.Errorf("ожидали ErrInventoryStack, получили %v", err)
	}
}

// TestInventoryEquipValidation — слот/класс проверяются до записи.
func TestInventoryEquipValidation(t *testing.T) {
	store := newTestStore(t)
	charID := newTestCharacter(t, store, "Слот")
	st := NewInventoryState(0, 0)
	st.Equipped["head"] = &InventoryItem{Slug: "bolter_gun", Count: 1}
	if _, err := store.SyncInventory(charID, st, "tactical", "sm"); err == nil {
		t.Fatal("оружие в слот головы не должно проходить")
	}
}

// TestMultipleCharactersPerAccount — инвентарь изолирован по ID персонажа.
func TestMultipleCharactersPerAccount(t *testing.T) {
	store := newTestStore(t)
	accountID, err := store.CreateAccount("multi", "hash")
	if err != nil {
		t.Fatalf("аккаунт: %v", err)
	}
	for _, name := range []string{"Воин", "Жрец"} {
		if err := store.CreateCharacter(&Character{
			AccountID: accountID, Name: name, Faction: "sm", ClassID: "tactical",
			Level: 1, Talents: "{}", Quests: "{}", Inventory: "{}",
		}); err != nil {
			t.Fatalf("персонаж %q: %v", name, err)
		}
	}
	chars, err := store.ListCharacters(accountID)
	if err != nil || len(chars) != 2 {
		t.Fatalf("ListCharacters: %v (%d персонажей)", err, len(chars))
	}
	if chars[0].ID == chars[1].ID {
		t.Fatal("персонажи получили одинаковый ID")
	}
	first, second := chars[0].ID, chars[1].ID
	if _, err := store.SyncInventory(first, NewInventoryState(111, 0), "tactical", "sm"); err != nil {
		t.Fatalf("SyncInventory: %v", err)
	}
	if err := store.SaveProgression(second, 7, 500, 2, "psyker"); err != nil {
		t.Fatalf("SaveProgression: %v", err)
	}
	a, _ := store.GetCharacter(first)
	b, _ := store.GetCharacter(second)
	if !strings.Contains(a.Inventory, "111") || strings.Contains(b.Inventory, "111") {
		t.Errorf("инвентарь не изолирован: A=%q B=%q", a.Inventory, b.Inventory)
	}
	if a.Level != 1 || b.Level != 7 || b.ClassID != "psyker" {
		t.Errorf("прогресс не изолирован: A=%d B=%d/%s", a.Level, b.Level, b.ClassID)
	}

	sess := newSessions()
	tok := sess.create(accountID, 1)
	_, selected, ok := sess.character(tok, store)
	if !ok || selected != first {
		t.Errorf("fallback выбор: %d, хотели %d", selected, first)
	}
	if !sess.selectCharacter(tok, second) {
		t.Fatal("selectCharacter")
	}
	_, selected, _ = sess.character(tok, store)
	if selected != second {
		t.Errorf("выбор не сохранился: %d, хотели %d", selected, second)
	}
}

// TestCharacterPayloadInventory — клиент получает инвентарь объектом
// (не строкой), с дефолтами при пустой/битой записи в БД.
func TestCharacterPayloadInventory(t *testing.T) {
	ch := &Character{Name: "Тест", Talents: "{}", Quests: "{}",
		Inventory: `{"gold":7,"bags":[{"id":"plasteel","count":3}],"equipped":{}}`}
	payload := characterPayload(nil, ch, ch.Quests)
	inv, ok := payload["inventory"].(map[string]any)
	if !ok {
		t.Fatalf("inventory должен быть объектом, получили %T", payload["inventory"])
	}
	if intOf(inv["gold"]) != 7 {
		t.Errorf("золото: %v, хотели 7", inv["gold"])
	}
	// Битая запись и пустая — клиент получает безопасные дефолты.
	for _, raw := range []string{"", "{", "not json"} {
		ch2 := &Character{Inventory: raw}
		inv2, ok := characterPayload(nil, ch2, ch2.Quests)["inventory"].(map[string]any)
		if !ok {
			t.Fatalf("инвентарь %q: не объект", raw)
		}
		if intOf(inv2["gold"]) != 0 {
			t.Errorf("инвентарь %q: золото %v, хотели 0", raw, inv2["gold"])
		}
	}
}
