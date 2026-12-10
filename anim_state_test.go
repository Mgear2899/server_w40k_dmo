package main

import "testing"

// Сервер явно сообщает клиенту анимацию: idle/run/melee/fire/death.
// Иначе state=attack не различает ближний бой и стрельбу, и нужные клипы
// (melee_1/2, fire, hit, death_*) у гвардейца не включались.
func TestEnemyAnimStates(t *testing.T) {
	h, p := testHubWithPlayer("p1", 1, 0, 1)
	p.st.Faction = "chaos" // гвардия (sm) воюет с хаосом, не со своими
	p.faction = "chaos"
	em := newEnemyManager(h)
	def := mobByID("imperial_infantry")
	em.mobs["imperial_infantry"] = def
	em.enemies["g1"] = &Enemy{
		id: "g1", mobID: "imperial_infantry",
		state: EnemyState{ID: "g1", X: 0, Z: 0, HP: 62, MaxHP: 62, Faction: "sm"},
		brain: "idle", homeX: 0, homeZ: 0, spawned: true, faction: "sm",
	}

	// Вблизи (1 м < melee_range 2.2) — клип ближнего боя.
	em.tick()
	if a := em.enemies["g1"].state.Anim; a != "melee" {
		t.Fatalf("вблизи anim=%q, хотели melee", a)
	}

	// Средняя дистанция (< ranged_range 18) — стрельба.
	p.st.X = 10
	em.tick()
	if a := em.enemies["g1"].state.Anim; a != "fire" {
		t.Fatalf("на расстоянии anim=%q, хотели fire", a)
	}

	// Вне агро — покой.
	p.st.X = 200
	em.tick()
	if a := em.enemies["g1"].state.Anim; a != "idle" {
		t.Fatalf("вне агро anim=%q, хотели idle", a)
	}

	// Смерть — клип death.
	em.damageLocked(em.enemies["g1"], 999, "p1", true)
	if a := em.enemies["g1"].state.Anim; a != "death" {
		t.Fatalf("при смерти anim=%q, хотели death", a)
	}
}
