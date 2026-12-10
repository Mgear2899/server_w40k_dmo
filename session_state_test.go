// Тесты сохранения состояния боя при выходе игрока: HP/мана/патроны/смерть/
// труп приходят вместе с state-пакетом, нормализуются сервером и пишутся в
// БД при отключении, чтобы восстановиться при следующем входе.
package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestNormalizeSessionState(t *testing.T) {
	raw := []byte(`{"state":2,"hp":37.5,"mana":64,"max_mana":120,"weapon_slot":1,
		"ammo":[[12,90],[0,0]],"corpse":[3.5,0.25,-12.75],"loc":"main",
		"junk":"ignore"}`)
	s, ok := normalizeSessionState(raw)
	if !ok {
		t.Fatal("валидное состояние отклонено")
	}
	if s.State != 2 || s.HP != 37.5 || s.Mana != 64 || s.MaxMana != 120 ||
		s.WeaponSlot != 1 || s.Loc != "main" {
		t.Fatalf("поля потеряны: %+v", s)
	}
	if len(s.Ammo) != 2 || s.Ammo[0][0] != 12 || s.Ammo[0][1] != 90 {
		t.Fatalf("патроны потеряны: %v", s.Ammo)
	}
	if len(s.Corpse) != 3 || s.Corpse[2] != -12.75 {
		t.Fatalf("труп потерян: %v", s.Corpse)
	}

	// Мусор сводится к безопасным значениям, а не валится в БД как есть.
	bad := []byte(`{"state":99,"hp":1e9,"weapon_slot":7,"loc":"hack",
		"corpse":[1e9,0,0],"ammo":[[999999999,-5]]}`)
	s2, ok := normalizeSessionState(bad)
	if !ok {
		t.Fatal("мусорное состояние должно нормализоваться, а не отклоняться")
	}
	if s2.State != 0 || s2.HP != 1e5 || s2.WeaponSlot != 0 || s2.Loc != "main" {
		t.Fatalf("нормализация полей: %+v", s2)
	}
	if s2.Corpse != nil {
		t.Fatalf("битые координаты трупа должны отбрасываться: %v", s2.Corpse)
	}
	if s2.Ammo[0][0] != 1e6 || s2.Ammo[0][1] != 0 {
		t.Fatalf("нормализация патронов: %v", s2.Ammo)
	}
	if _, ok := normalizeSessionState([]byte(`not json`)); ok {
		t.Fatal("не-JSON должен отклоняться")
	}
}

func TestSessionStatePersistsOnExit(t *testing.T) {
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatalf("хранилище: %v", err)
	}
	accID, err := store.CreateAccount("session_player", "hash")
	if err != nil {
		t.Fatalf("аккаунт: %v", err)
	}
	ch := &Character{AccountID: accID, Name: "Воин", Faction: "sm", ClassID: "tactical"}
	if err := store.CreateCharacter(ch); err != nil {
		t.Fatalf("персонаж: %v", err)
	}

	raw := []byte(`{"state":3,"hp":0,"mana":25,"max_mana":120,"weapon_slot":1,
		"ammo":[[8,60],[14,0]],"corpse":[1.5,0.75,-42],"loc":"main"}`)
	s, ok := normalizeSessionState(raw)
	if !ok {
		t.Fatal("нормализация")
	}

	// Имитируем выход: unregister сохраняет состояние до удаления клиента.
	hub := newHub()
	hub.store = store
	c := &Client{id: "p1", nick: "Воин", accountID: ch.ID, hub: hub, session: s, hasSession: true}
	hub.clients[c.id] = c
	hub.unregister(c)

	got, err := store.GetCharacter(ch.ID)
	if err != nil {
		t.Fatalf("читаем персонажа: %v", err)
	}
	var back sessionState
	if err := json.Unmarshal([]byte(got.SessionState), &back); err != nil {
		t.Fatalf("состояние не JSON: %v (%q)", err, got.SessionState)
	}
	if back.State != 3 || back.Mana != 25 || back.MaxMana != 120 ||
		back.WeaponSlot != 1 || len(back.Corpse) != 3 || back.Corpse[2] != -42 {
		t.Fatalf("состояние не восстановилось: %+v", back)
	}
	if back.Ammo[0][0] != 8 || back.Ammo[1][0] != 14 {
		t.Fatalf("патроны не восстановились: %v", back.Ammo)
	}

	// Клиент получает состояние объектом в payload персонажа.
	payload := characterPayload(nil, got, "{}")
	nested, ok := payload["session_state"].(map[string]any)
	if !ok || nested["state"] != float64(3) {
		t.Fatalf("session_state в payload: %v", payload["session_state"])
	}
}
