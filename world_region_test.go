package main

import "testing"

// testHubWithClients — two clients: one on the winter land, one on the forest.
func testHubWithClients() (*Hub, *Client, *Client) {
	h := &Hub{clients: map[string]*Client{}}
	winter := &Client{send: make(chan Message, 4), loc: "main", stSeen: true}
	winter.st.X = 0
	forest := &Client{send: make(chan Message, 4), loc: "main", stSeen: true}
	forest.st.X = 500 // вторая земля
	h.clients["winter"] = winter
	h.clients["forest"] = forest
	return h, winter, forest
}

// TestWeatherNotSentToForest — метель/снег не уходят на вторую землю.
func TestWeatherNotSentToForest(t *testing.T) {
	h, winter, forest := testHubWithClients()
	snap := WorldState{Weather: "blizzard", WeatherLeft: 120, Intensity: 0.8}
	h.broadcastWorldFiltered(snap)

	wm := (<-winter.send).World
	if wm == nil || wm.Weather != "blizzard" {
		t.Fatalf("зима: погода не доставлена: %+v", wm)
	}
	fm := (<-forest.send).World
	if fm == nil || fm.Weather != "" || fm.WeatherLeft != 0 || fm.Intensity != 0 {
		t.Fatalf("вторая земля: погода должна быть пустой, получили %+v", fm)
	}
}

// TestEventBuffNotSentToForest — мировой бафф ритуала не действует на второй земле.
func TestEventBuffNotSentToForest(t *testing.T) {
	h, winter, forest := testHubWithClients()
	snap := &EventState{ID: "ritual", Status: "completed",
		BuffFaction: "chaos", BuffDmg: 0.25, BuffLeft: 300}
	h.broadcastEventFiltered("main", snap)

	we := (<-winter.send).Event
	if we == nil || we.BuffFaction != "chaos" || we.BuffDmg == 0 {
		t.Fatalf("зима: бафф не доставлен: %+v", we)
	}
	fe := (<-forest.send).Event
	if fe == nil || fe.BuffFaction != "" || fe.BuffDmg != 0 || fe.BuffLeft != 0 {
		t.Fatalf("вторая земля: бафф должен быть вырезан, получили %+v", fe)
	}
	if fe.ID != "ritual" {
		t.Fatalf("вторая земля: состояние ивента потерялось: %+v", fe)
	}
}
