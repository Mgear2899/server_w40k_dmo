package main

import "testing"

// testCaptureManager — точка захвата в центре карты без БД и клиентов:
// проверяем правила захвата (круг, жизнь, локация, перезахват).
func testCaptureManager() *CaptureManager {
	return &CaptureManager{
		hub: &Hub{clients: map[string]*Client{}},
		site: EventSite{
			ID: "site_capture_center", Kind: captureKind, Name: "ЦЕНТР ПОЛЯ",
			X: 0, Z: 0, Radius: 5, Enabled: true,
		},
	}
}

func captureClient(id, faction, loc string, x, z, hp float64) *Client {
	return &Client{
		id: id, nick: id, faction: faction, loc: loc,
		st:     PlayerState{X: x, Z: z, HP: hp},
		stSeen: true,
	}
}

// Хаос берёт нейтральную точку; Империум перебивает её; повторный захват
// той же фракцией не меняет владельца.
func TestCaptureRecapture(t *testing.T) {
	cm := testCaptureManager()
	cm.capture(captureClient("p1", factionChaos, "main", 1, 1, 100), "")
	if cm.owner != factionChaos {
		t.Fatalf("владелец точки = %q, ожидали %q", cm.owner, factionChaos)
	}
	snap := cm.snapshot()
	if snap == nil || !snap.Captured || snap.Owner != factionChaos {
		t.Fatalf("снимок точки неверен: %+v", snap)
	}

	// Повторный захват той же фракцией — отказ.
	cm.capture(captureClient("p1b", factionChaos, "main", 0, 0, 100), "")
	if cm.owner != factionChaos {
		t.Fatalf("повторный захват сменил владельца на %q", cm.owner)
	}

	// Враг перебивает точку — владелец меняется на sm.
	cm.capture(captureClient("p2", factionSM, "main", 0, 0, 100), "")
	if cm.owner != factionSM {
		t.Fatalf("перезахват не сработал: владелец = %q, ожидали %q",
			cm.owner, factionSM)
	}
}

// Вне круга, мёртвый и не в «main» точку не берут.
func TestCaptureValidation(t *testing.T) {
	cases := []struct {
		name string
		c    *Client
	}{
		{"вне круга", captureClient("p1", factionSM, "main", 20, 0, 100)},
		{"мёртвый", captureClient("p2", factionSM, "main", 0, 0, 0)},
		{"в Кузне", captureClient("p3", factionSM, "forge", 0, 0, 100)},
	}
	for _, tc := range cases {
		cm := testCaptureManager()
		cm.capture(tc.c, "")
		if cm.owner != "" {
			t.Fatalf("%s: точку взяли (%q), а не должны", tc.name, cm.owner)
		}
	}
}

// Снимок состояния для клиентов: координаты/радиус — из event_sites,
// нейтральная точка помечена как незахваченная.
func TestCaptureSnapshot(t *testing.T) {
	cm := testCaptureManager()
	snap := cm.snapshot()
	if snap == nil {
		t.Fatal("снимок точки nil")
	}
	if snap.Captured || snap.Owner != "" {
		t.Fatalf("новая точка должна быть нейтральной: %+v", snap)
	}
	if snap.X != 0 || snap.Z != 0 || snap.Radius != 5 {
		t.Fatalf("координаты/радиус точки неверны: %+v", snap)
	}
}
