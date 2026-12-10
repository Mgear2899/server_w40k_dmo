package main

import (
	"math"
	"testing"
)

// Все стартовые точки из defaultSpawns должны стоять на проходимой,
// связной с открытым полем территории — иначе моб застрянет в горе/озере
// и никогда не догонит игрока (то же проверяет `-nav` по БД).
func TestDefaultSpawnsWalkable(t *testing.T) {
	g := newNavGrid(nil)
	reach := navReach(g)
	ids := map[string]bool{}
	for _, sp := range defaultSpawns {
		if ids[sp.ID] {
			t.Errorf("дубль ID точки спавна: %s", sp.ID)
		}
		ids[sp.ID] = true
		if issue, _ := navPointIssue(g, reach, sp.X, sp.Z); issue != "" {
			t.Errorf("спавн %s (%s) на (%.0f,%.0f): %s", sp.ID, sp.MobID, sp.X, sp.Z, issue)
		}
	}
	if len(defaultSpawns) < 50 {
		t.Errorf("слишком мало точек спавна: %d", len(defaultSpawns))
	}
}

// Мобы рождаются и остаются на поверхности рельефа: сервер шлёт Y из
// общего с клиентом heightmap, иначе модель уходит под землю на холме
// и висит в воздухе в низине.
func TestMobsFollowTerrainHeight(t *testing.T) {
	em := newEnemyManager(nil)
	for _, sp := range defaultSpawns {
		em.spawnLocked(sp)
		e := em.enemies[sp.ID]
		if e == nil {
			t.Fatalf("точка %s не заспавнилась", sp.ID)
		}
		want := sp.Y
		if want == 0 {
			want = mobGroundY(sp.X, sp.Z)
		}
		if math.Abs(e.state.Y-want) > 1e-9 {
			t.Errorf("спавн %s: Y=%.3f, земля=%.3f", sp.ID, e.state.Y, want)
		}
		// Шаг по полю тоже должен пересчитать Y под новые X/Z.
		em.moveStraight(e, e.state.X+6, e.state.Z, 1.0, false)
		want = mobGroundY(e.state.X, e.state.Z)
		if math.Abs(e.state.Y-want) > 1e-9 {
			t.Errorf("движение %s: Y=%.3f, земля=%.3f", sp.ID, e.state.Y, want)
		}
	}
}

// Новые типы пехоты обязаны существовать и ссылаться на реальные модели.
func TestInfantryMobsSeeded(t *testing.T) {
	want := map[string]string{
		"imperial_infantry": "imperial_guard_guardsman.glb",
		"chaos_infantry":    "chaos_space_marine.glb",
	}
	found := map[string]bool{}
	for _, m := range defaultMobs {
		if path, ok := want[m.ID]; ok {
			found[m.ID] = true
			if m.KillTag != "tyranid" {
				t.Errorf("%s: kill_tag = %q, хотели tyranid (счёт квестов)", m.ID, m.KillTag)
			}
			if len(m.Model) < len(path) || m.Model[len(m.Model)-len(path):] != path {
				t.Errorf("%s: модель %q не заканчивается на %q", m.ID, m.Model, path)
			}
		}
	}
	for id := range want {
		if !found[id] {
			t.Errorf("тип моба %s не засеян", id)
		}
	}
}
