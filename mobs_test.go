// Юнит-тесты редких монстров: границы шанса появления точки (respawn_chance)
// и скрытие dormancy-врагов из снимка для клиентов.
//
// Запуск: cd server && go test ./...
package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestRollSpawn — границы шанса появления точки: <=0 или >=1 означает
// «всегда» (нулевое значение Go-структуры безопасно), 0<chance<1 — бросок.
func TestRollSpawn(t *testing.T) {
	em := &EnemyManager{}
	cases := []struct {
		chance float64
		want   bool
	}{
		{0.0, true},          // <=0 — всегда (страховка для строк без значения)
		{-0.5, true},         // <=0 — всегда
		{1.0, true},          // >=1 — всегда
		{1.5, true},          // >=1 — всегда
		{0.000000001, false}, // почти никогда; rand.Float64() < 1e-9 практически невероятно
	}
	for _, c := range cases {
		for i := 0; i < 100; i++ {
			if got := em.rollSpawn(MobSpawn{RespawnChance: c.chance}); got != c.want {
				t.Fatalf("rollSpawn(%.6f) = %v, хотели %v", c.chance, got, c.want)
			}
		}
	}
}

// TestSnapshotSkipsDormant — dormancy-враги (spawned=false) не попадают
// в снимок: клиентам они не видны, пока шанс не выпадет.
func TestSnapshotSkipsDormant(t *testing.T) {
	em := newEnemyManager(nil)
	em.enemies["a"] = &Enemy{id: "a", spawned: true, state: EnemyState{ID: "a"}}
	em.enemies["d"] = &Enemy{id: "d", spawned: false, state: EnemyState{ID: "d"}}
	snap := em.snapshot()
	if len(snap) != 1 || snap[0].ID != "a" {
		t.Fatalf("snapshot = %+v, хотели только «a» (dormant скрыт)", snap)
	}
}

// TestDefaultSpawnsReferenceMobs — каждая сидовая точка спавна ссылается на
// существующий сидовый тип. Иначе сервер молча подставит fallbackMob, и в
// игре будет не то имя/модель, что лежит в БД (именно так «пропадал» зоантроп
// у точек e46/e47 после переименования mobs.id).
func TestDefaultSpawnsReferenceMobs(t *testing.T) {
	known := make(map[string]bool, len(defaultMobs))
	for _, m := range defaultMobs {
		known[m.ID] = true
	}
	for _, sp := range defaultSpawns {
		if !known[sp.MobID] {
			t.Errorf("точка %s ссылается на mob_id=%q, которого нет в defaultMobs", sp.ID, sp.MobID)
		}
	}
}

// TestRollWander — точки патруля (wander_radius): радиус вокруг дома,
// вне полосы баз, радиус 0 — патруля нет.
func TestRollWander(t *testing.T) {
	if _, _, ok := rollWander(0, 0, 0); ok {
		t.Fatal("wander_radius=0 не должен давать точки патруля")
	}
	for i := 0; i < 500; i++ {
		x, z, ok := rollWander(-130, 10, 25)
		if !ok {
			t.Fatalf("radius=25 у дома (-130,10): точка не подобралась (i=%d)", i)
		}
		dx, dz := x-(-130), z-10
		if math.Hypot(dx, dz) > 25.0001 {
			t.Fatalf("точка патруля вне радиуса: (%.2f,%.2f)", x, z)
		}
		if baseZone(z) {
			t.Fatalf("точка патруля в полосе баз: z=%.2f", z)
		}
	}
	// Дом у самого края полосы баз (z=80): часть бросков отклоняется,
	// но рабочая точка вне базы и в радиусе.
	for i := 0; i < 100; i++ {
		if x, z, ok := rollWander(0, 80, 25); ok {
			if baseZone(z) || math.Hypot(x-0, z-80) > 25.0001 {
				t.Fatalf("край карты: точка (%.2f,%.2f) невалидна", x, z)
			}
		}
	}
}

// TestAPIMobsKeepsDBStats — GET /api/mobs отдаёт статы ровно как в БД:
// никакого скалирования hp/урона/XP по уровню (level — только подпись и
// затухание опыта у high-level игроков).
func TestAPIMobsKeepsDBStats(t *testing.T) {
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.MobRows = []Mob{{
		ID: "zoanthrope", Name: "ЗОАНТРОП", Level: 6,
		HP: 73, XP: 29, MeleeDamage: 10.5, RangedDamage: 13.5,
	}}
	rec := httptest.NewRecorder()
	apiGetMobs(store)(rec, httptest.NewRequest(http.MethodGet, "/api/mobs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/mobs: код %d, тело %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Mobs []Mob `json:"mobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("разбор ответа: %v", err)
	}
	if len(body.Mobs) != 1 {
		t.Fatalf("мобов в ответе %d, хотели 1", len(body.Mobs))
	}
	m := body.Mobs[0]
	if m.HP != 73 || m.XP != 29 ||
		math.Abs(m.MeleeDamage-10.5) > 1e-9 || math.Abs(m.RangedDamage-13.5) > 1e-9 {
		t.Fatalf("GET /api/mobs изменил статы из БД: %+v", m)
	}
}
