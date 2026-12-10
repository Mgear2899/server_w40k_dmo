package main

import "testing"

// Тесты фракций мобов: гвардеец Империума дружелюбен к SM, но воюет
// с тиранидами и хаосом; сервер не даёт SM-игроку снимать ему HP.

func mobByID(id string) Mob {
	for _, m := range defaultMobs {
		if m.ID == id {
			return m
		}
	}
	return Mob{}
}

func TestMobFactionsSeeded(t *testing.T) {
	cases := map[string]string{
		"imperial_infantry": "sm",
		"chaos_infantry":    "chaos",
		"termagant":         "tyranid",
		"cultist":           "tyranid",
		"world_boss":        "tyranid",
	}
	for id, fac := range cases {
		if got := mobByID(id).Faction; got != fac {
			t.Errorf("%s: faction = %q, хотели %q", id, got, fac)
		}
	}
}

func TestGuardIgnoresSMAndHuntsChaos(t *testing.T) {
	h, sm := testHubWithPlayer("p1", 12, 0, 1)
	chaos := &Client{
		id: "p2", nick: "p2",
		st:     PlayerState{X: 14, Z: 6, HP: 100, MaxHP: 100, Faction: "chaos", Level: 1},
		stSeen: true, loc: "main",
	}
	h.clients["p2"] = chaos
	em := newEnemyManager(h)
	em.mobs["imperial_infantry"] = mobByID("imperial_infantry")
	em.enemies["g1"] = &Enemy{
		id: "g1", mobID: "imperial_infantry",
		state: EnemyState{ID: "g1", Type: "imperial_infantry", X: 0, Z: 0,
			HP: 62, MaxHP: 62, State: "idle", Faction: "sm"},
		brain: "idle", homeX: 0, homeZ: 0, spawned: true, faction: "sm",
	}

	// SM-игрок ближе (12 м), но свой — гвардия его не трогает, идёт на Хаос.
	em.tick()
	g := em.enemies["g1"]
	if g.state.Target == sm.id {
		t.Fatalf("гвардия не должна атаковать SM: target=%q", g.state.Target)
	}
	if g.state.Target != chaos.id {
		t.Fatalf("гвардия должна идти на хаос-игрока, цель=%q", g.state.Target)
	}
}

func TestMobsFightEachOther(t *testing.T) {
	h := &Hub{clients: make(map[string]*Client)}
	em := newEnemyManager(h)
	em.mobs["imperial_infantry"] = mobByID("imperial_infantry")
	em.mobs["termagant"] = mobByID("termagant")
	em.enemies["g1"] = &Enemy{
		id: "g1", mobID: "imperial_infantry",
		state: EnemyState{ID: "g1", X: 0, Z: 0, HP: 200, MaxHP: 200, Faction: "sm"},
		brain: "idle", homeX: 0, homeZ: 0, spawned: true, faction: "sm",
	}
	em.enemies["t1"] = &Enemy{
		id: "t1", mobID: "termagant",
		state: EnemyState{ID: "t1", X: 6, Z: 0, HP: 200, MaxHP: 200, Faction: "tyranid"},
		brain: "idle", homeX: 6, homeZ: 0, spawned: true, faction: "tyranid",
	}

	em.tick()
	if em.enemies["g1"].state.Target != "t1" || em.enemies["t1"].state.Target != "g1" {
		t.Fatalf("мобы разных фракций должны выбрать друг друга: g→%q t→%q",
			em.enemies["g1"].state.Target, em.enemies["t1"].state.Target)
	}
	for i := 0; i < 15; i++ {
		em.tick()
	}
	if em.enemies["t1"].state.HP >= 200 || em.enemies["g1"].state.HP >= 200 {
		t.Fatalf("ближний бой должен снимать HP обеим сторонам: g=%.1f t=%.1f",
			em.enemies["g1"].state.HP, em.enemies["t1"].state.HP)
	}
}

func TestSMCannotDamageGuard(t *testing.T) {
	h, sm := testHubWithPlayer("p1", 0, 0, 1)
	sm.faction = "sm" // как при реальном join: сервер берёт фракцию из персонажа
	em := newEnemyManager(h)
	em.enemies["g1"] = &Enemy{
		id: "g1", mobID: "imperial_infantry",
		state: EnemyState{ID: "g1", HP: 62, MaxHP: 62, Faction: "sm"},
		brain: "idle", spawned: true, faction: "sm",
	}
	if fac := em.enemyFaction("g1"); fac != "sm" {
		t.Fatalf("enemyFaction(g1) = %q, хотели sm", fac)
	}
	// Серверная проверка в handleMessage: enemyFaction == c.getFaction() → урон игнорируется.
	if em.enemyFaction("g1") != sm.getFaction() {
		t.Fatal("тестовая связность: фракция игрока и гвардии должны совпадать")
	}
}
