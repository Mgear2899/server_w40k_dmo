// Юнит-тесты state-сообщения: визуал экипировки для соседей (equipped) —
// санитизация и учёт в stateChanged (смена предметов на месте тоже
// должна рассылаться, иначе соседи не увидят новый скин).
//
// Запуск: cd server && go test ./...
package main

import (
	"reflect"
	"strings"
	"testing"
)

// TestSanitizeEquipped — в снапшот соседям попадают только слоты аватара
// и короткие id предметов; мусор и пустые значения отбрасываются.
func TestSanitizeEquipped(t *testing.T) {
	long := strings.Repeat("x", 33)
	cases := []struct {
		name string
		in   map[string]string
		want map[string]string
	}{
		{"nil", nil, nil},
		{"пусто", map[string]string{}, nil},
		{"чужие слоты", map[string]string{"pants": "x", "ring1": "y"}, nil},
		{"пустое значение", map[string]string{"weapon": ""}, nil},
		{"слишком длинный id", map[string]string{"weapon": long}, nil},
		{"валидные слоты", map[string]string{
			"weapon": "chainsword", "head": "iron_helm", "feet": "grav_boots", "pants": "x",
			"armor": "reinforced_plate", "right_hand": "sm_chainsword_epic",
			"left_hand": "sm_bolt_pistol_common", "backpack": "sm_devastator_backpack_common",
		}, map[string]string{
			"weapon": "chainsword", "head": "iron_helm", "feet": "grav_boots",
			"armor": "reinforced_plate", "right_hand": "sm_chainsword_epic",
			"left_hand": "sm_bolt_pistol_common", "backpack": "sm_devastator_backpack_common",
		}},
	}
	for _, c := range cases {
		got := sanitizeEquipped(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: sanitizeEquipped(%v) = %v, хотели %v", c.name, c.in, got, c.want)
		}
	}
}

// TestStateChangedEquipped — смена предметов на стоящем игроке считается
// изменением состояния (иначе обновление не уйдёт соседям).
func TestStateChangedEquipped(t *testing.T) {
	base := PlayerState{
		X: 1, Y: 0.75, Z: 2, Yaw: 0.5, HP: 100, MaxHP: 100,
		Class: "scout", Armor: "#2b3f63",
		Equipped: map[string]string{"weapon": "bolter_gun"},
	}
	moved := base
	moved.Equipped = map[string]string{"weapon": "chainsword"}
	if !stateChanged(base, moved) {
		t.Errorf("смена экипировки должна считаться изменением состояния")
	}
	same := base
	same.Equipped = map[string]string{"weapon": "bolter_gun"} // другая map, те же данные
	if stateChanged(base, same) {
		t.Errorf("тот же визуал не должен считаться изменением состояния")
	}
}

// TestStateChangedWeaponSlot — переключение слота оружия (модель предмета
// ↔ классовое оружие) соседи должны видеть без смены позиции.
func TestStateChangedWeaponSlot(t *testing.T) {
	base := PlayerState{X: 1, Y: 0.75, Z: 2, Yaw: 0.5, HP: 100, MaxHP: 100,
		Class: "assault", Armor: "#b89b4d", WeaponSlot: 0}
	switched := base
	switched.WeaponSlot = 1
	if !stateChanged(base, switched) {
		t.Errorf("смена слота оружия должна считаться изменением состояния")
	}
	slot2 := base
	slot2.WeaponSlot = clampSlot(7) // мусор сводится к 0
	if clampSlot(7) != 0 || clampSlot(1) != 1 {
		t.Errorf("clampSlot: ожидалось 0/1, получено %d/%d", clampSlot(7), clampSlot(1))
	}
	if stateChanged(base, slot2) {
		t.Errorf("неизвестный слот не должен считаться изменением состояния")
	}
}
