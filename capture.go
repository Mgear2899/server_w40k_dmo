package main

import (
	"encoding/json"
	"log"
	"sync"
)

// CaptureState — состояние точки захвата для клиентов (wire JSON).
type CaptureState struct {
	Owner    string  `json:"owner"`    // "" | "sm" | "chaos" — кто взял точку
	Captured bool    `json:"captured"` // точка уже занята
	X        float64 `json:"x"`
	Z        float64 `json:"z"`
	Radius   float64 `json:"radius"`
	Name     string  `json:"name"`
	Site     string  `json:"site"`
}

// CaptureManager — точка захвата в центре карты: ОБЩАЯ для всех игроков.
//
// Площадка живёт в таблице event_sites (kind='capture'), колонка owner —
// кто её взял. Сервер — источник истины: клиент присылает сообщение
// capture_point, сервер проверяет, что игрок действительно стоит в круге
// точки, и записывает владельца в БД. Второй захват невозможен: владелец
// не меняется, пока строка не почищена админом (UPDATE event_sites SET
// owner=”). Состояние рассылается всем клиентам локации (message capture),
// поэтому луч над точкой и её цвет на карте одинаковы у всех: красный —
// Хаос, синий — Империум, белый — нейтрально.
type CaptureManager struct {
	hub   *Hub
	store Storage
	mu    sync.RWMutex
	site  EventSite // площадка из event_sites (kind='capture')
	owner string    // "", "sm", "chaos"
	last  string    // JSON последней рассылки (чтобы не слать одно и то же)
}

func newCaptureManager(hub *Hub, store Storage) *CaptureManager {
	cm := &CaptureManager{hub: hub, store: store}
	cm.reload()
	return cm
}

// reload — перечитать площадку из БД (раз в 30 сек) и подхватить
// владельца, записанного ранее (точка переживает рестарт сервера).
func (cm *CaptureManager) reload() {
	sites, err := cm.store.EventSites()
	if err != nil {
		log.Printf("захват: чтение площадок из БД: %v", err)
		return
	}
	for i := range sites {
		if sites[i].Kind != "capture" {
			continue
		}
		cm.mu.Lock()
		cm.site = sites[i]
		// Владелец — всегда из БД: так админский сброс
		// (UPDATE event_sites SET owner='') возвращает точку в нейтраль.
		cm.owner = sites[i].Owner
		cm.mu.Unlock()
		return
	}
}

// siteLocked — площадка точки (пустая — точки в БД нет).
func (cm *CaptureManager) siteLocked() EventSite { return cm.site }

// capture — попытка захвата точки клиентом. Нейтральную или вражескую точку
// можно перебить (владелец меняется). Повторный захват своей же точки — отказ
// (бонус не растёт). В ЛЮБОМ случае клиенту уходит текущее состояние точки
// (type=capture), чтобы он не ждал и отобразил переход «захвачена → нейтральна
// → идёт захват».
func (cm *CaptureManager) capture(c *Client, wantFaction string) {
	if c == nil {
		return
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.site.ID == "" {
		cm.sendToLocked(c) // площадки нет — но клиенту всё равно отвечаем
		return
	}
	if c.getLoc() != "main" {
		cm.sendToLocked(c)
		return
	}
	owner := wantFaction
	if owner == "" {
		owner = c.getFaction()
	}
	if owner == "" {
		owner = factionSM
	}
	log.Printf("захват: запрос от %s: wantFaction=%q accountFaction=%q currentOwner=%q",
		c.id, wantFaction, c.getFaction(), cm.owner)
	if cm.owner == owner {
		// Точка уже наша — второй раз нельзя, сообщаем текущего владельца.
		cm.sendToLocked(c)
		return
	}
	st, ok := c.state()
	if !ok || st.HP <= 0 {
		cm.sendToLocked(c)
		return
	}
	// Игрок должен стоять в круге точки.
	radius := cm.site.Radius
	if radius <= 0 {
		radius = 5
	}
	dx := st.X - cm.site.X
	dz := st.Z - cm.site.Z
	if dx*dx+dz*dz > radius*radius {
		cm.sendToLocked(c)
		return
	}
	cm.owner = owner
	cm.writeOwnerLocked(owner)
	cm.broadcastLocked()
	log.Printf("захват: точка %s взята фракцией %s (игрок %s)", cm.site.ID, owner, c.id)
}

// sendToLocked — ответить клиенту текущим снимком состояния (вызывать под мьютексом).
func (cm *CaptureManager) sendToLocked(c *Client) {
	snap := cm.snapshotLocked()
	if c.getLoc() != "main" {
		snap = nil
	}
	trySend(c, Message{Type: "capture", Capture: snap})
}

// writeOwnerLocked — записать владельца в БД (переживает рестарт сервера).
func (cm *CaptureManager) writeOwnerLocked(owner string) {
	if cm.store == nil || cm.site.ID == "" {
		return
	}
	if err := cm.store.SaveEventSiteOwner(cm.site.ID, owner); err != nil {
		log.Printf("захват: запись владельца в БД: %v", err)
	}
}

// snapshotLocked — состояние точки для рассылки (nil — точки нет).
func (cm *CaptureManager) snapshotLocked() *CaptureState {
	if cm.site.ID == "" {
		return nil
	}
	return &CaptureState{
		Owner:    cm.owner,
		Captured: cm.owner != "",
		X:        cm.site.X,
		Z:        cm.site.Z,
		Radius:   cm.site.Radius,
		Name:     cm.site.Name,
		Site:     cm.site.ID,
	}
}

// snapshot — состояние точки (копия) для чтения из других мест.
func (cm *CaptureManager) snapshot() *CaptureState {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.snapshotLocked()
}

// broadcastLocked — рассылка всем клиентам локации (только при смене).
func (cm *CaptureManager) broadcastLocked() {
	snap := cm.snapshotLocked()
	if snap == nil {
		return
	}
	key := ""
	if b, err := json.Marshal(snap); err == nil {
		key = string(b)
	}
	if key == cm.last {
		return
	}
	cm.last = key
	cm.hub.broadcastLocation("main", Message{Type: "capture", Capture: snap})
}

// sendTo — состояние точки клиенту при входе в мир.
func (cm *CaptureManager) sendTo(c *Client) {
	cm.mu.RLock()
	snap := cm.snapshotLocked()
	cm.mu.RUnlock()
	if c.getLoc() != "main" {
		snap = nil
	}
	trySend(c, Message{Type: "capture", Capture: snap})
}

// broadcast — рассылка (наружу, без мьютекса).
func (cm *CaptureManager) broadcast() {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.broadcastLocked()
}
