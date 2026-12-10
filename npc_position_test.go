package main

import (
	"path/filepath"
	"testing"
)

func TestNPCPositionPersists(t *testing.T) {
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateNPC(&NPC{ID: "test_npc", Name: "Тест"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateNPCPosition("test_npc", 12.5, 0.25, -7.75); err != nil {
		t.Fatal(err)
	}
	list, err := store.NPCs()
	if err != nil {
		t.Fatal(err)
	}
	var found *NPC
	for i := range list {
		if list[i].ID == "test_npc" {
			found = &list[i]
		}
	}
	if found == nil {
		t.Fatal("NPC не найден")
	}
	if found.PosX != 12.5 || found.PosY != 0.25 || found.PosZ != -7.75 {
		t.Fatalf("позиция не сохранилась: %+v", found)
	}
	// Перезагрузка хранилища — позиция должна остаться на диске.
	reloaded, err := NewJSONStore(store.path)
	if err != nil {
		t.Fatal(err)
	}
	list2, err := reloaded.NPCs()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range list2 {
		if n.ID == "test_npc" && n.PosX == 12.5 && n.PosZ == -7.75 {
			return
		}
	}
	t.Fatal("позиция не пережила перезагрузку")
}
