package main

import "testing"

func setTestLoot(mob map[string][]MobLoot, ref map[int][]ReferenceLoot) {
	lootCache.mu.Lock()
	lootCache.mob = mob
	lootCache.ref = ref
	lootCache.mu.Unlock()
}

func itemEntries(items []DroppedItem) map[int]bool {
	out := map[int]bool{}
	for _, it := range items {
		out[it.Entry] = true
	}
	return out
}

func TestLootIndependentRoll(t *testing.T) {
	setTestLoot(map[string][]MobLoot{
		"m1": {
			{MobID: "m1", ItemEntry: 1, Chance: 100, MinCount: 1, MaxCount: 1},
			{MobID: "m1", ItemEntry: 2, Chance: 0, MinCount: 1, MaxCount: 1},
		},
	}, nil)

	for i := 0; i < 20; i++ {
		items := RollLoot("m1", nil, nil)
		if len(items) != 1 || items[0].Entry != 1 {
			t.Fatalf("independent roll = %v, want exactly entry 1", items)
		}
	}
}

func TestLootGroupExactlyOne(t *testing.T) {
	setTestLoot(map[string][]MobLoot{
		"m2": {
			{MobID: "m2", ItemEntry: 1, Chance: 50, GroupID: 1, MinCount: 1, MaxCount: 1},
			{MobID: "m2", ItemEntry: 2, Chance: 50, GroupID: 1, MinCount: 1, MaxCount: 1},
			{MobID: "m2", ItemEntry: 3, Chance: 100, GroupID: 2, MinCount: 1, MaxCount: 1},
		},
	}, nil)

	for i := 0; i < 100; i++ {
		items := RollLoot("m2", nil, nil)
		if len(items) != 2 {
			t.Fatalf("group roll gave %d items, want exactly 2 (one per group): %v", len(items), items)
		}
		got := itemEntries(items)
		if !got[3] || (!got[1] && !got[2]) || (got[1] && got[2]) {
			t.Fatalf("bad group choice: %v", got)
		}
	}
}

func TestLootQuestAndMaxOwned(t *testing.T) {
	setTestLoot(map[string][]MobLoot{
		"m3": {
			{MobID: "m3", ItemEntry: 23, Chance: 100, MinCount: 1, MaxCount: 1,
				QuestID: "q_sm_salvage", MaxOwned: 3},
		},
	}, nil)

	if got := RollLoot("m3", nil, nil); len(got) != 0 {
		t.Fatalf("quest item dropped without active quest: %v", got)
	}
	active := map[string]bool{"q_sm_salvage": true}
	if got := RollLoot("m3", active, nil); len(got) != 1 || got[0].Entry != 23 || !got[0].Quest {
		t.Fatalf("quest item with active quest = %v", got)
	}
	if got := RollLoot("m3", active, map[int]int{23: 3}); len(got) != 0 {
		t.Fatalf("quest item dropped above max_owned: %v", got)
	}
	done := map[string]bool{"q_sm_salvage": false}
	if got := RollLoot("m3", done, nil); len(got) != 0 {
		t.Fatalf("quest item dropped after quest was turned in: %v", got)
	}
}

func TestLootReferencePool(t *testing.T) {
	setTestLoot(map[string][]MobLoot{
		"m4": {{MobID: "m4", ItemEntry: 0, Chance: 100, MinCount: 1, MaxCount: 1, ReferenceID: 7}},
	}, map[int][]ReferenceLoot{
		7: {{ID: 7, Name: "pool", ItemEntry: 3, Chance: 100, GroupID: 0, MinCount: 2, MaxCount: 2}},
	})

	got := RollLoot("m4", nil, nil)
	if len(got) != 1 || got[0].Entry != 3 || got[0].Count != 2 {
		t.Fatalf("reference loot = %v, want entry 3 x2", got)
	}
}

func TestKillerOf(t *testing.T) {
	if got := killerOf("p7", true); got != "p7" {
		t.Fatalf("кредитованный урон: killer=%q, want p7", got)
	}
	if got := killerOf("p7", false); got != "" {
		t.Fatalf("турель/ловушка (no_credit): killer=%q, want пусто", got)
	}
	if got := killerOf("", true); got != "" {
		t.Fatalf("урон без источника: killer=%q, want пусто", got)
	}
}
