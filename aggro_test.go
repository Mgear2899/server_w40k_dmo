package main

import (
	"testing"
	"time"
)

// Хелпер: хаб с одним игроком и менеджер мобов с одним мобом.
func testHubWithPlayer(id string, x, z float64, level int) (*Hub, *Client) {
	h := &Hub{clients: make(map[string]*Client)}
	c := &Client{
		id: id, nick: id,
		st: PlayerState{
			X: x, Y: 0, Z: z, Yaw: 0,
			HP: 100, MaxHP: 100, Faction: "sm", Level: level,
		},
		stSeen: true,
		loc:    "main",
	}
	h.clients[id] = c
	return h, c
}

// Выстрел по мобу → моб задирается на стрелка и бежит к нему,
// даже если стрелок дальше радиуса агро.
func TestAggroOnDamage(t *testing.T) {
	// Стрелок в 30 м: радиус агро моба 25 м (вне радиуса), но до поводка
	// (35 м от точки спавна) моб дотянется.
	h, shooter := testHubWithPlayer("p1", 30, -40, 1)
	em := newEnemyManager(h)
	// Моб стоит у точки спавна (0,−40).
	em.enemies["e1"] = &Enemy{
		id: "e1", mobID: "termagant",
		state: EnemyState{ID: "e1", Type: "termagant", X: 0, Y: 0, Z: -40, HP: 100, MaxHP: 100, State: "idle"},
		brain: "idle",
		homeX: 0, homeZ: -40,
		spawned: true,
	}

	// До выстрела моб ни на кого не смотрит (стрелок вне радиуса агро).
	em.tick()
	if e := em.enemies["e1"]; e.brain != "idle" || e.state.Target != "" {
		t.Fatalf("до выстрела моб должен быть idle, а не %q (цель %q)", e.brain, e.state.Target)
	}

	// Выстрел: клиент шлёт enemy_hit с своим ID.
	em.damage("e1", 5, shooter.id, true)
	e := em.enemies["e1"]
	if e.aggroID != shooter.id {
		t.Fatalf("после выстрела моб должен помнить стрелка (%q), а не %q", shooter.id, e.aggroID)
	}
	if e.brain != "chase" {
		t.Fatalf("после выстрела моб должен броситься в погоню, а не %q", e.brain)
	}

	// Тики ИИ: цель — стрелок, моб идёт к нему (даже вне радиуса агро).
	for i := 0; i < 10; i++ {
		em.tick()
	}
	e = em.enemies["e1"]
	if e.state.Target != shooter.id {
		t.Fatalf("целью моба должен быть стрелок (%q), а не %q", shooter.id, e.state.Target)
	}
	if e.brain == "idle" {
		t.Fatalf("моб должен преследовать стрелка, а не стоять")
	}
	// Моб приближается к стрелку.
	if e.state.X <= 0 {
		t.Fatalf("моб должен идти к стрелку (x=%.2f)", e.state.X)
	}
	// И не возвращается к idle, пока помнит обидчика.
	for i := 0; i < 5; i++ {
		em.tick()
	}
	if e = em.enemies["e1"]; e.brain == "idle" {
		t.Fatalf("моб, в которого выстрелили, не должен забывать обидчика")
	}
}

// Моб не должен раздражаться на выстрел игрока своей фракции
// (ивентовые стражи не переходят на своих).
func TestAggroOnDamageIgnoresSameFaction(t *testing.T) {
	h, shooter := testHubWithPlayer("p1", 60, -40, 1)
	em := newEnemyManager(h)
	em.enemies["g1"] = &Enemy{
		id: "g1", mobID: "imperial_infantry",
		state: EnemyState{ID: "g1", Type: "imperial_infantry", X: 0, Y: 0, Z: -40, HP: 100, MaxHP: 100, State: "idle"},
		brain: "idle",
		homeX: 0, homeZ: -40,
		spawned: true,
		faction: "sm", // страж площадки: не агрится на Спейс Маринов
	}
	em.damage("g1", 5, shooter.id, true)
	e := em.enemies["g1"]
	if e.aggroID != "" {
		t.Fatalf("страж своей фракции не должен задираться на стрелка, а не %q", e.aggroID)
	}
	em.tick()
	if e.state.Target != "" {
		t.Fatalf("страж своей фракции не должен переходить на стрелка, цель %q", e.state.Target)
	}
}

// Память об обидчике истекает: моб возвращается к обычному поведению.
func TestAggroMemoryExpires(t *testing.T) {
	h, shooter := testHubWithPlayer("p1", 60, -40, 1)
	em := newEnemyManager(h)
	em.enemies["e1"] = &Enemy{
		id: "e1", mobID: "termagant",
		state: EnemyState{ID: "e1", Type: "termagant", X: 0, Y: 0, Z: -40, HP: 100, MaxHP: 100, State: "idle"},
		brain: "idle",
		homeX: 0, homeZ: -40,
		spawned: true,
	}
	em.damage("e1", 5, shooter.id, true)
	em.enemies["e1"].aggroUntil = time.Now().Add(-time.Second) // память истекла
	em.tick()
	e := em.enemies["e1"]
	if e.aggroID != "" {
		t.Fatalf("после истечения памяти моб должен забыть обидчика, а не %q", e.aggroID)
	}
	if e.state.Target != "" {
		t.Fatalf("после истечения памяти моб не должен ни на кого идти, цель %q", e.state.Target)
	}
}
