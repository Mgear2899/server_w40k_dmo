// Мировые ивенты карты: «Ритуал культистов» (усиливает Силы Хауса),
// ГЛОБАЛЬНЫЙ эвент — МИРОВОЙ БОСС, который выходит на карту и КРИЧИТ на всех,
// и «Огневая поддержка» (bombing) — ивент Спейс Маринов: гвардейцы вызывают
// ковровую бомбардировку в случайной точке карты.
//
// Расписание (как в WoW): у ивентов есть ФИКСИРОВАННЫЕ площадки в БД
// (таблица event_sites) — «где происходят ивенты». Новые площадки добавляются
// обычным INSERT; сервер подтягивает их сам (раз в 30 секунд) и пишет состояние
// старта/финиша ОБНОВЛЕНИЕМ той же строки (status/started_at/finished_at) —
// новых записей не накапливается, никакого спама в таблицу. Между ивентами —
// пауза event_interval, у каждой площадки дополнительно свой кулдаун
// interval_sec (у босса — дольше, он редкий).
//
// Рассылка состояния всем клиентам WS:
//
//	{"type":"event","event":{"id":"site_ritual_warp","kind":"ritual","status":"active", ...}}
//
// Механика ритуала (kind='ritual'):
//   - на площадке спавнятся культисты-стражи — не респавнятся, каждый убитый
//     сбивает прогресс;
//   - обряд идёт event_duration секунд, пока в круге нет живых игроков
//     Спейс Маринов (стоять в круге — подавление обряда);
//   - успех — бафф фракции Сил Хауса: +event_buff_dmg к урону на
//     event_buff_duration секунд; провал (таймаут или все стражи убиты) — нет.
//
// Механика огневой поддержки (kind='bombing') — задержка «для SM»:
//   - на площадке спавнятся гвардейцы mobs["imperial_infantry"] (фракция SM:
//     на Марины не агрятся, на Хаос — да);
//   - вызов идёт event_duration секунд, пока в круге нет живых игроков Хауса;
//   - все гвардейцы убиты / время вышло — вызов сорван (failed);
//   - успех — КОВРОВАЯ БОМБАРДИРОВКА: ~bombStrikeSec секунд серия взрывов
//     (fx type=explosion всем клиентам) в случайной зоне карты: урон хаусу
//     (игрокам фракции chaos и мобам); стражи SM и игроки Маринов не страдают.
//
// Механика мир-босса (kind='boss'):
//   - спавнится mobs["world_boss"] на площадке (гигант, elite, не респавнится);
//   - сообщений о появлении НЕТ (виден на карте, в трекере HUD и журнале);
//   - КРИЧИТ на всю карту (type=chat, yell=true) каждые boss_yell_every секунд —
//     сама реплика читается из БД (mobs.yells монстра world_boss, админ правит
//     SQL-ом); на клиенте — строка в чате (без баннера/облачка, решение игроков);
//   - убит — completed («boss_slain», прощальный крик mobs.yell_death),
//     не убит за boss_duration сек — уходит («boss_escaped», mobs.yell_escaped).
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	ritualKind   = "ritual"  // тип ивента: ритуал культистов
	bossKind     = "boss"    // тип ивента: мир-босс (глобальный)
	bombingKind  = "bombing" // тип ивента: огневая поддержка (ковровая бомбардировка)
	captureKind  = "capture" // тип площадки: точка захвата (не ивент, всегда в центре)
	factionSM    = "sm"      // подавляют обряд только Спейс Марины
	factionChaos = "chaos"   // получают бафф за успех; их и бомбит поддержка

	ritualCultists     = 5    // стражей-культистов на площадке
	ritualKillPenalty  = 0.10 // -10% прогресса за убитого культиста
	ritualRadius       = 12.0 // радиус круга обряда по умолчанию, м
	eventFirstMaxDelay = 60.0 // первый ивент не позже чем через N сек
	eventSiteReload    = 30.0 // перечитывание event_sites из БД, сек

	bombingGuards   = 5     // гвардейцев на площадке огневой поддержки
	bombStrikeSec   = 9.0   // длительность бомбардировки после успеха, сек
	bombBlastsTick  = 3     // взрывов за секунду-тик бомбардировки
	bombBlastRadius = 20.0  // радиус урона одного взрыва, м
	bombSpread      = 26.0  // разброс взрывов вокруг центра зоны удара, м
	bombPlayerDmg   = 45.0  // урон игроку Хауса за взрыв (после брони)
	bombMobDmg      = 70.0  // урон мобу за взрыв
	bombMapHalf     = 130.0 // |x|,|z| <=: центр зоны вне полос баз (|z|<80)
	bombMapCoreZ    = 80.0  // чтобы бомбардировка не падала на полосы баз
)

// EventState — состояние ивента для рассылки клиентам (wire JSON).
type EventState struct {
	ID          string  `json:"id"`     // ID площадки (event_sites)
	Kind        string  `json:"kind"`   // "ritual" | "boss" | "bombing"
	Status      string  `json:"status"` // "active" | "completed" | "failed"
	Site        string  `json:"site"`   // название площадки
	X           float64 `json:"x"`
	Z           float64 `json:"z"`
	Radius      float64 `json:"radius"`                 // круг обряда (у босса 0)
	Progress    float64 `json:"progress"`               // 0..1
	Duration    float64 `json:"duration"`               // длительность, сек
	Left        float64 `json:"left"`                   // осталось секунд активности
	Suppressed  bool    `json:"suppressed"`             // ритуал подавлен игроками
	BuffFaction string  `json:"buff_faction,omitempty"` // "chaos"
	BuffDmg     float64 `json:"buff_dmg,omitempty"`
	BuffLeft    float64 `json:"buff_left,omitempty"` // осталось баффа, сек
}

// airstrikePhase — фаза ковровой бомбардировки после успеха ивента bombing:
// серия взрывов в случайной зоне карты до until; следующий залп в next.
type airstrikePhase struct {
	cx, cz float64   // центр зоны удара (случайная точка карты)
	until  time.Time // конец бомбардировки
	next   time.Time // следующий залп взрывов
}

// EventManager — мировые ивенты: расписание по площадкам из БД, механика
// ритуала и мир-босса, бафф, рассылка WS. Записи в БД — только UPDATE
// строки площадки при старте/финише (без спама).
type EventManager struct {
	hub   *Hub
	store Storage
	// Локация мира, где идут все ивенты этого менеджера: крики босса,
	// системные строки, состояние и взрывы рассылаются только игрокам этой
	// локации (см. hub.broadcastLocation). Ивенты идут на большой карте
	// ("main"); игроки Кузни «Горн» ("forge") их не получают.
	location string

	mu           sync.RWMutex
	cur          *EventState     // текущий (или последний завершённый) ивент
	cultists     []string        // ID стражей текущего ритуала
	guards       []string        // ID гвардейцев площадки огневой поддержки
	strike       *airstrikePhase // фаза бомбардировки (nil — её нет)
	bossID       string          // ID мир-босса ("" — босса нет)
	sites        []EventSite     // площадки event_sites (зеркало БД)
	sitesAt      time.Time       // когда sites перечитывались
	bootAt       time.Time       // старта процесса (для кулдауна площадок)
	started      bool            // были ли ивенты в истории БД
	idleSince    time.Time       // когда начался простой (нет активного ивента)
	lastJSON     string          // последняя рассылка (дедуп)
	interval     float64         // кэш event_interval из настроек
	setAt        time.Time       // когда кэш настроек обновлялся
	buffUntil    time.Time       // конец баффа Сил Хауса
	buffDmg      float64         // прирост урона баффа
	bossNextYell time.Time       // когда следующий крик босса
}

func newEventManager(hub *Hub, store Storage) *EventManager {
	em := &EventManager{hub: hub, store: store, location: "main"}
	// Смерть стража-культиста сбивает прогресс обряда (см. EnemyManager.damage).
	if hub.enemies != nil {
		hub.enemies.onCultistDead = em.onCultistDead
	}
	return em
}

// recover — восстановление после рестарта по площадкам event_sites из БД:
// возобновить активный ивент, закрыть истёкший, вернуть бафф, задать расписание.
func (em *EventManager) recover(now time.Time) {
	em.bootAt = now
	sites, err := em.store.EventSites()
	if err != nil {
		log.Printf("ивенты: чтение площадок из БД: %v", err)
	}
	em.sites = sites
	em.sitesAt = now

	duration := settingFloat(em.store, "event_duration", 120)
	buffDur := settingFloat(em.store, "event_buff_duration", 300)

	// Последний завершённый ивент (для клиентов, вошедших после рестарта)
	// и наличие истории (первый ивент после пустой БД — не позже минуты).
	var latestFin *time.Time
	for i := range em.sites {
		s := &em.sites[i]
		if s.StartedAt != nil || s.FinishedAt != nil {
			em.started = true
		}
		if s.FinishedAt != nil && (latestFin == nil || s.FinishedAt.After(*latestFin)) {
			latestFin = s.FinishedAt
		}
	}

	// 1. Незавершённый ивент (строка площадки в status='active'): возобновляем
	// либо закрываем задним числом, если время вышло, пока сервера не было.
	for i := range em.sites {
		s := &em.sites[i]
		if s.Status != "active" || s.StartedAt == nil || em.cur != nil {
			continue
		}
		kind := s.Kind
		if kind == "" {
			kind = ritualKind
		}
		dur := duration
		if kind == bossKind {
			dur = em.bossDuration()
		}
		elapsed := now.Sub(*s.StartedAt).Seconds()
		radius := s.Radius
		if (kind == ritualKind || kind == bombingKind) && radius <= 0 {
			radius = ritualRadius
		}
		if elapsed >= 0 && elapsed < dur {
			em.cur = &EventState{
				ID: s.ID, Kind: kind, Status: "active",
				Site: s.Name, X: s.X, Z: s.Z, Radius: radius,
				Duration: dur, Left: dur - elapsed,
			}
			switch kind {
			case bossKind:
				em.bossID = "boss_" + s.ID
				em.hub.enemies.spawnWorldBoss(em.bossID, s.X, s.Z)
				em.bossNextYell = now.Add(
					time.Duration(em.bossYellEvery() * float64(time.Second)))
			case bombingKind:
				em.cur.Progress = math.Min(elapsed/dur, 0.99)
				em.spawnGuards(s.ID, s.X, s.Z, radius)
			default: // ritualKind
				em.cur.Progress = math.Min(elapsed/dur, 0.99)
				em.spawnCultists(s.ID, s.X, s.Z, radius)
			}
			log.Printf("ивенты: %s %s возобновлён — осталось %.0f сек",
				kind, s.ID, dur-elapsed)
		} else {
			finished := s.StartedAt.Add(time.Duration(dur * float64(time.Second)))
			result := "timeout"
			if kind == bossKind {
				result = "boss_escaped"
			}
			if err := em.store.SaveEventSiteState(s.ID, "idle", finished, result); err != nil {
				log.Printf("ивенты: закрытие истёкшей площадки %s: %v", s.ID, err)
			}
			t := finished
			s.Status, s.FinishedAt, s.LastResult = "idle", &t, result
			log.Printf("ивенты: %s %s истёк вне сервера — закрыт (%s)",
				kind, s.ID, result)
		}
	}

	// 2. Последний завершённый ивент — состояние для клиентов, вошедших после
	// рестарта: итог и бафф видны по снапшоту при join, активного нет.
	if em.cur == nil && latestFin != nil {
		for i := range em.sites {
			s := &em.sites[i]
			if s.FinishedAt == nil || !s.FinishedAt.Equal(*latestFin) {
				continue
			}
			kind := s.Kind
			if kind == "" {
				kind = ritualKind
			}
			status := "failed"
			if s.LastResult == "chaos_buff" || s.LastResult == "boss_slain" ||
				s.LastResult == "bombing" {
				status = "completed"
			}
			em.cur = &EventState{
				ID: s.ID, Kind: kind, Status: status,
				Site: s.Name, X: s.X, Z: s.Z, Radius: s.Radius,
				Duration: duration, Left: 0,
			}
			break
		}
	}

	// 3. Расписание: простой отсчитывается от завершения последнего ивента
	// (либо от старта сервера, если ивентов ещё не было). Интервал во время
	// простоя перечитывается из настроек — PUT /api/settings действует на лету.
	if em.cur == nil || em.cur.Status != "active" {
		if latestFin != nil {
			em.idleSince = *latestFin
		} else {
			em.idleSince = now
		}
	}

	// 4. Бафф последнего успешного ритуала — если окно ещё не истекло.
	var buffFin *time.Time
	for i := range em.sites {
		s := &em.sites[i]
		if s.LastResult == "chaos_buff" && s.FinishedAt != nil &&
			s.FinishedAt.Add(time.Duration(buffDur*float64(time.Second))).After(now) &&
			(buffFin == nil || s.FinishedAt.After(*buffFin)) {
			buffFin = s.FinishedAt
		}
	}
	if buffFin != nil {
		em.applyBuff(*buffFin, buffDur)
	}
}

// run — фоновая горутина: тик раз в секунду (расписание, механика, рассылка).
func (em *EventManager) run() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		em.tick()
	}
}

func (em *EventManager) tick() {
	now := time.Now()
	em.mu.Lock()
	defer em.mu.Unlock()

	// Перечитываем площадки из БД: админ может добавить точку ивента,
	// сервер подхватывает её без рестарта.
	if em.sitesAt.IsZero() || now.Sub(em.sitesAt) > eventSiteReload*time.Second {
		em.reloadSites(now)
	}

	// Расписание: простой >= паузы и есть готовая площадка.
	if (em.cur == nil || em.cur.Status != "active") && !em.idleSince.IsZero() {
		// Первый ивент после старта сервера — не позже минуты; далее —
		// полный интервал event_interval из настроек (читается на лету).
		delaySec := em.intervalSec()
		if !em.started && delaySec > eventFirstMaxDelay {
			delaySec = eventFirstMaxDelay
		}
		if now.Sub(em.idleSince) >= time.Duration(delaySec*float64(time.Second)) {
			if site, ok := em.pickSiteLocked(now); ok {
				em.startLocked(now, site)
			}
		}
	}

	// Активный ивент: подавление/прогресс ритуала либо крики/таймер босса.
	if em.cur != nil && em.cur.Status == "active" {
		em.stepLocked(now)
	}

	em.broadcastLocked(now)
}

// reloadSites — перечитать площадки из БД (при ошибке оставляем старые).
func (em *EventManager) reloadSites(now time.Time) {
	sites, err := em.store.EventSites()
	if err != nil {
		log.Printf("ивенты: чтение площадок из БД: %v", err)
	} else {
		em.sites = sites
	}
	em.sitesAt = now
}

// readyAt — момент, когда площадка снова готова принять ивент.
func (em *EventManager) readyAt(s EventSite) time.Time {
	if s.FinishedAt != nil {
		// Кулдаун площадки после её финиша (interval_sec).
		return s.FinishedAt.Add(
			time.Duration(s.IntervalSec * float64(time.Second)))
	}
	if s.Kind == bossKind {
		// Ещё не запускалась: босс не участвует в «первом» быстром ивенте —
		// только по своему интервалу после старта сервера (редкий эвент).
		return em.bootAt.Add(
			time.Duration(s.IntervalSec * float64(time.Second)))
	}
	// Ещё не запускалась: ритуалы и огневая поддержка готовы сразу —
	// темп задаёт event_interval.
	return em.bootAt
}

// pickSiteLocked — случайная готовая площадка (false — свободных нет).
func (em *EventManager) pickSiteLocked(now time.Time) (EventSite, bool) {
	ready := make([]EventSite, 0, len(em.sites))
	for _, s := range em.sites {
		if !s.Enabled || s.Status == "active" {
			continue
		}
		if s.Kind == captureKind {
			continue // точка захвата — не ивент: она всегда в центре карты
		}
		if !now.Before(em.readyAt(s)) {
			ready = append(ready, s)
		}
	}
	if len(ready) == 0 {
		return EventSite{}, false
	}
	return ready[rand.Intn(len(ready))], true
}

// markSite — обновить локальное зеркало строки площадки: расписание читает
// его каждую секунду, БД перечитывается раз в 30 с.
func (em *EventManager) markSite(id, status string, at time.Time, result string) {
	for i := range em.sites {
		if em.sites[i].ID != id {
			continue
		}
		t := at
		if status == "active" {
			em.sites[i].Status = "active"
			em.sites[i].StartedAt = &t
			em.sites[i].FinishedAt = nil
			em.sites[i].LastResult = ""
		} else {
			em.sites[i].Status = "idle"
			em.sites[i].FinishedAt = &t
			em.sites[i].LastResult = result
		}
		return
	}
}

// startLocked — начать ивент на площадке: UPDATE строки в БД (новых записей
// нет), спавн (стражи либо босс), объявление в чате.
func (em *EventManager) startLocked(now time.Time, site EventSite) {
	kind := site.Kind
	if kind == "" {
		kind = ritualKind
	}
	var duration float64
	if kind == bossKind {
		duration = em.bossDuration()
	} else {
		duration = settingFloat(em.store, "event_duration", 120)
		if duration < 1 {
			duration = 120
		}
	}

	// Состояние площадки — одна UPDATE-строка, без INSERT.
	if err := em.store.SaveEventSiteState(site.ID, "active", now, ""); err != nil {
		// Повтор через 15 секунд: idleSince = now + 15 - delay (см. tick).
		log.Printf("ивенты: старт площадки %s в БД не удалось (%v) — повтор через 15 сек",
			site.ID, err)
		delaySec := em.intervalSec()
		if !em.started && delaySec > eventFirstMaxDelay {
			delaySec = eventFirstMaxDelay
		}
		em.idleSince = now.Add(15*time.Second -
			time.Duration(delaySec*float64(time.Second)))
		return
	}
	em.markSite(site.ID, "active", now, "")

	em.started = true
	em.cur = &EventState{
		ID: site.ID, Kind: kind, Status: "active",
		Site: site.Name, X: site.X, Z: site.Z, Radius: site.Radius,
		Progress: 0, Duration: duration, Left: duration,
	}
	em.idleSince = time.Time{} // ивент активен — расписание задастся при финише
	em.lastJSON = ""

	if kind == bossKind {
		em.bossID = "boss_" + site.ID
		em.hub.enemies.spawnWorldBoss(em.bossID, site.X, site.Z)
		// Без сообщений о появлении босса (по просьбе игроков): босс виден
		// на карте/мини-карте и в трекере HUD, крики — по расписанию позже.
		em.bossNextYell = now.Add(
			time.Duration(em.bossYellEvery() * float64(time.Second)))
		log.Printf("ивенты: МИРОВОЙ БОСС %q вышел на площадку %q (%.0f сек)",
			em.bossName(), site.Name, duration)
	} else {
		radius := site.Radius
		if radius <= 0 {
			radius = ritualRadius
		}
		em.cur.Radius = radius
		if kind == bombingKind {
			em.spawnGuards(site.ID, site.X, site.Z, radius)
			// Без сообщения о старте (по просьбе игроков): площадка видна
			// на карте, трекер HUD — «вызов огневой поддержки».
			log.Printf("ивенты: началась огневая поддержка %s у %q (%.0f сек, гвардейцев %d)",
				site.ID, site.Name, duration, bombingGuards)
		} else {
			em.spawnCultists(site.ID, site.X, site.Z, radius)
			// Без сообщения о старте ивента (по просьбе игроков): площадка видна
			// на карте, полоса прогресса и таймер — в HUD.
			log.Printf("ивенты: начался ритуал %s у %q (%.0f сек, стражей %d)",
				site.ID, site.Name, duration, ritualCultists)
		}
	}
}

// stepLocked — один секундный шаг активного ивента.
func (em *EventManager) stepLocked(now time.Time) {
	cur := em.cur
	cur.Left -= 1.0
	if cur.Left < 0 {
		cur.Left = 0
	}
	if cur.Kind == bossKind {
		em.stepBossLocked(now)
		return
	}
	if cur.Kind == bombingKind {
		em.stepBombingLocked(now)
		return
	}

	// Подавление: живой Спейс Марин в круге обряда останавливает ритуал.
	suppressed := false
	em.hub.mu.RLock()
	clients := make([]*Client, 0, len(em.hub.clients))
	for _, c := range em.hub.clients {
		clients = append(clients, c)
	}
	em.hub.mu.RUnlock()
	for _, c := range clients {
		st, seen := c.state()
		if !seen || st.HP <= 0 || c.getLoc() != em.location {
			continue // игроки другой карты в локальных координатах не подавляют
		}
		if c.getFaction() != factionSM {
			continue
		}
		dx, dz := st.X-cur.X, st.Z-cur.Z
		if dx*dx+dz*dz <= cur.Radius*cur.Radius {
			suppressed = true
			break
		}
	}
	cur.Suppressed = suppressed
	if !suppressed {
		cur.Progress += 1.0 / cur.Duration
	}

	// Все стражи убиты — обряд сорван.
	if em.hub.enemies.aliveCount(em.cultists) == 0 {
		em.finishLocked(now, "failed", "cultists_slain")
		return
	}
	// Эпсилон: прогресс копится суммой 1/duration — из-за погрешности
	// float64 последний шаг даёт 0.9999999999999989 вместо 1.0.
	if cur.Progress >= 1.0-1e-9 {
		cur.Progress = 1.0
		em.finishLocked(now, "completed", "chaos_buff")
		return
	}
	if cur.Left <= 0 {
		em.finishLocked(now, "failed", "timeout")
		return
	}
}

// stepBossLocked — секундный шаг мирового босса: смерть, крики, таймер ухода.
func (em *EventManager) stepBossLocked(now time.Time) {
	cur := em.cur
	// Босс убит — сразу фиксируем победу (труп остаётся до уборки ивентом).
	if em.bossID != "" && em.hub.enemies.aliveCount([]string{em.bossID}) == 0 {
		em.finishLocked(now, "completed", "boss_slain")
		return
	}
	// Крики на всю карту каждые boss_yell_every секунд (yell=true — красная
	// строка в чате на клиенте; сами фразы читаются из БД — mobs.yells босса).
	if now.After(em.bossNextYell) {
		em.bossNextYell = now.Add(
			time.Duration(em.bossYellEvery() * float64(time.Second)))
		if yells := em.hub.enemies.getMobDef("world_boss").Yells; len(yells) > 0 {
			em.sysYell(em.bossName(), yells[rand.Intn(len(yells))], em.bossID)
		}
	}
	if cur.Left <= 0 {
		em.finishLocked(now, "failed", "boss_escaped")
	}
}

// stepBombingLocked — секундный шаг ивента «Огневая поддержка» (bombing):
// подавление Хаосом, прогресс вызова, провал по гвардейцам/таймеру; после
// успеха — фаза бомбардировки (живёт по своему таймеру до until).
func (em *EventManager) stepBombingLocked(now time.Time) {
	cur := em.cur
	if em.strike != nil {
		// Вызов принят — идут взрывы; Left уже считает время бомбардировки.
		em.stepAirstrikeLocked(now)
		return
	}

	// Подавление: живой игрок Хауса в круге срывает вызов огневой поддержки
	// (зеркало ритуала: там подавляют Спейс Марины).
	suppressed := false
	em.hub.mu.RLock()
	clients := make([]*Client, 0, len(em.hub.clients))
	for _, c := range em.hub.clients {
		clients = append(clients, c)
	}
	em.hub.mu.RUnlock()
	for _, c := range clients {
		st, seen := c.state()
		if !seen || st.HP <= 0 || c.getLoc() != em.location {
			continue // игроки другой карты не подавляют вызов
		}
		if c.getFaction() != factionChaos {
			continue
		}
		dx, dz := st.X-cur.X, st.Z-cur.Z
		if dx*dx+dz*dz <= cur.Radius*cur.Radius {
			suppressed = true
			break
		}
	}
	cur.Suppressed = suppressed
	if !suppressed {
		cur.Progress += 1.0 / cur.Duration
	}

	// Все гвардейцы убиты — вызов сорван (как стражи ритуала).
	if em.hub.enemies.aliveCount(em.guards) == 0 {
		em.finishLocked(now, "failed", "guards_slain")
		return
	}
	if cur.Progress >= 1.0-1e-9 {
		cur.Progress = 1.0
		cur.Suppressed = false
		em.startAirstrikeLocked(now)
		return
	}
	if cur.Left <= 0 {
		em.finishLocked(now, "failed", "timeout")
		return
	}
}

// startAirstrikeLocked — вызов принят: запуск КОВРОВОЙ БОМБАРДИРОВКИ в
// случайной зоне карты (вне полос баз: |z| < bombMapCoreZ). Форма площадки не
// бомбит — урон хаусу и мобам, свои (SM) в зоне не страдают; визуал взрывов —
// fx kind="explosion" клиентам локации ивента (даже издалека видно вспышки).
func (em *EventManager) startAirstrikeLocked(now time.Time) {
	em.strike = &airstrikePhase{
		cx:    rand.Float64()*2*bombMapHalf - bombMapHalf,
		cz:    (rand.Float64()*2 - 1) * bombMapCoreZ,
		until: now.Add(time.Duration(bombStrikeSec * float64(time.Second))),
		next:  now, // первый залп — сразу
	}
	em.cur.Left = bombStrikeSec // трекер HUD отсчитывает время бомбардировки
	// Без текста в чате (просьба игроков): бомбардировку видно по взрывам
	// и зоне на карте, лишние надписи не показываем.
	log.Printf("ивенты: %s бомбардировка в зоне (%.0f, %.0f), %.0f сек",
		em.cur.ID, em.strike.cx, em.strike.cz, bombStrikeSec)
}

// stepAirstrikeLocked — секундный шаг бомбардировки: залп взрывов в случайных
// точках зоны, затем закрытие ивента как успешного.
func (em *EventManager) stepAirstrikeLocked(now time.Time) {
	s := em.strike
	if s == nil || now.Before(s.next) {
		return
	}
	s.next = now.Add(time.Second) // залп один раз в секунду-тик
	for i := 0; i < bombBlastsTick; i++ {
		angle := rand.Float64() * 2 * math.Pi
		dist := math.Sqrt(rand.Float64()) * bombSpread
		x := s.cx + math.Cos(angle)*dist
		z := s.cz + math.Sin(angle)*dist
		// Не выходить за боевую часть карты (полосы баз не бомбим).
		x = math.Max(-bombMapHalf, math.Min(bombMapHalf, x))
		z = math.Max(-bombMapCoreZ, math.Min(bombMapCoreZ, z))
		em.blastLocked(x, z)
	}
	if !now.Before(s.until) {
		em.strike = nil
		em.finishLocked(now, "completed", "bombing")
	}
}

// blastLocked — один взрыв бомбардировки: урон игрокам Хауса и мобам в радиусе,
// fx-вспышка клиентам локации ивента. Игроки SM и анонимы (без персонажа) не
// страдают.
func (em *EventManager) blastLocked(x, z float64) {
	r2 := bombBlastRadius * bombBlastRadius
	em.hub.mu.RLock()
	clients := make([]*Client, 0, len(em.hub.clients))
	for _, c := range em.hub.clients {
		clients = append(clients, c)
	}
	em.hub.mu.RUnlock()
	for _, c := range clients {
		st, seen := c.state()
		if !seen || st.HP <= 0 || c.getFaction() != factionChaos || c.getLoc() != em.location {
			continue
		}
		dx, dz := st.X-x, st.Z-z
		if dx*dx+dz*dz > r2 {
			continue
		}
		trySend(c, Message{
			Type: "player_damaged", Amount: bombPlayerDmg, Source: "bombing",
		})
	}
	// Мобы: обычные и стражи Хауса бьются, стражи SM (своя поддержка) — нет.
	em.hub.enemies.areaDamage(x, z, bombBlastRadius, bombMobDmg)
	// Взрыв видят только игроки локации ивента — как и сама бомбардировка.
	em.hub.broadcastLocation(em.location, Message{
		Type: "fx", ID: "system",
		Fx: &FxEvent{Kind: "explosion", X: x, Y: 0, Z: z},
	})
}

// finishLocked — закрыть ивент: UPDATE строки площадки, уборка мобов, бафф, чат.
// finishLocked — закрытие активного ивента: фиксирует статус, убирает мобов
// и площадку, применяет бафф. Текстов ритуала/бомбардировки в чат больше нет
// (просьба игроков): их состояние видно в мире, на карте и в метке баффа.
func (em *EventManager) finishLocked(now time.Time, status, result string) {
	cur := em.cur
	cur.Status = status

	// Состояние площадки — одна UPDATE-строка (новых записей нет).
	if err := em.store.SaveEventSiteState(cur.ID, "idle", now, result); err != nil {
		log.Printf("ивенты: завершение площадки %s в БД: %v", cur.ID, err)
	}
	em.markSite(cur.ID, "idle", now, result)

	for _, id := range em.cultists {
		em.hub.enemies.removeEnemy(id)
	}
	em.cultists = nil
	for _, id := range em.guards {
		em.hub.enemies.removeEnemy(id)
	}
	em.guards = nil
	em.strike = nil // на всякий случай: фаза бомбардировки закрыта вместе с ивентом
	bossSrc := em.bossID
	if bossSrc != "" {
		em.hub.enemies.removeEnemy(bossSrc)
		em.bossID = ""
	}

	if status == "completed" && result == "chaos_buff" {
		em.applyBuff(now, settingFloat(em.store, "event_buff_duration", 300))
	}
	em.idleSince = now // расписание следующего ивента
	em.lastJSON = ""

	switch cur.Kind {
	case bossKind:
		// Прощальный (последний) крик — из БД (mobs.yell_death / mobs.yell_escaped,
		// админ правит SQL-ом; пусто — крикать нечего, молчим). Строки в чате.
		def := em.hub.enemies.getMobDef("world_boss")
		text := def.YellEscaped
		if status == "completed" {
			text = def.YellDeath
		}
		if text != "" {
			em.sysYell(em.bossName(), text, bossSrc)
		}
		log.Printf("ивенты: мир-босс %s завершён: %s (%s)", cur.ID, status, result)
	case bombingKind:
		// Тексты бомбардировки в чат не отправляем (просьба игроков):
		// событие видно по взрывам, карте и метке, лишние надписи не нужны.
		log.Printf("ивенты: огневая поддержка %s завершена: %s (%s), прогресс %.0f%%",
			cur.ID, status, result, cur.Progress*100)
	default: // ritualKind
		// Тексты ритуала в чат не отправляем (просьба игроков): событие
		// видно по красному столбу и карте, а результат — по баффу.
		log.Printf("ивенты: ритуал %s завершён: %s (%s), прогресс %.0f%%",
			cur.ID, status, result, cur.Progress*100)
	}
}

// onCultistDead — убит страж площадки (культист ритуала или гвардеец
// огневой поддержки): сбиваем прогресс вызова. Вызывается асинхронно
// (см. EnemyManager.damageLocked), эмитент мьютекс не держит.
func (em *EventManager) onCultistDead(id string) {
	em.mu.Lock()
	defer em.mu.Unlock()
	if em.cur == nil || em.cur.Status != "active" ||
		(em.cur.Kind != ritualKind && em.cur.Kind != bombingKind) {
		return
	}
	if em.cur.Kind == bombingKind {
		// Штраф только за СВОИХ гвардейцев площадки (прочие ивентовые мобы
		// сюда не попадают, но защищаемся осознанно).
		found := false
		for _, g := range em.guards {
			if g == id {
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	em.cur.Progress -= ritualKillPenalty
	if em.cur.Progress < 0 {
		em.cur.Progress = 0
	}
	if em.cur.Kind == bombingKind {
		log.Printf("ивенты: убит гвардеец %s — прогресс вызова поддержки %.0f%%",
			id, em.cur.Progress*100)
		return
	}
	log.Printf("ивенты: убит страж %s — прогресс ритуала %.0f%%",
		id, em.cur.Progress*100)
}

// spawnCultists — стражи-культисты по кругу площадки
// (ID: rit<id площадки>_<n> — детерминированы, возобновление найдёт тех же).
func (em *EventManager) spawnCultists(siteKey string, x, z, radius float64) {
	em.cultists = em.cultists[:0]
	for i := 0; i < ritualCultists; i++ {
		angle := float64(i) * (2 * math.Pi / ritualCultists)
		cx := x + math.Cos(angle)*radius*0.6
		cz := z + math.Sin(angle)*radius*0.6
		id := fmt.Sprintf("rit%s_%d", siteKey, i+1)
		// Стоят по кругу лицом В ЦЕНТР площадки (с DV-сигналом Yaw).
		yaw := math.Pi/2 - angle
		em.hub.enemies.spawnCultist(id, cx, cz, yaw)
		em.cultists = append(em.cultists, id)
	}
}

// spawnGuards — гвардейцы площадки огневой поддержки (bombing) по кругу
// (ID: grd<id площадки>_<n> — детерминированы для возобновления после рестарта).
func (em *EventManager) spawnGuards(siteKey string, x, z, radius float64) {
	em.guards = em.guards[:0]
	for i := 0; i < bombingGuards; i++ {
		angle := float64(i) * (2 * math.Pi / bombingGuards)
		cx := x + math.Cos(angle)*radius*0.6
		cz := z + math.Sin(angle)*radius*0.6
		id := fmt.Sprintf("grd%s_%d", siteKey, i+1)
		yaw := math.Pi/2 - angle
		em.hub.enemies.spawnGuard(id, cx, cz, yaw)
		em.guards = append(em.guards, id)
	}
}

// bossName — имя мир-босса из таблицы монстров (редактируется админом).
func (em *EventManager) bossName() string {
	if em.hub.enemies != nil {
		if n := em.hub.enemies.getMobDef("world_boss").Name; n != "" {
			return n
		}
	}
	return "ПРАВЯЩИЙ УМ"
}

// bossDuration — длительность ивента с боссом из настроек, сек.
func (em *EventManager) bossDuration() float64 {
	d := settingFloat(em.store, "boss_duration", 420)
	if d < 1 {
		d = 420
	}
	return d
}

// bossYellEvery — период криков босса из настроек, сек (защита от 0/мусора).
func (em *EventManager) bossYellEvery() float64 {
	every := settingFloat(em.store, "boss_yell_every", 25)
	if every < 5 {
		every = 25
	}
	return every
}

// applyBuff — бафф Сил Хауса, действующий с момента t.
func (em *EventManager) applyBuff(t time.Time, buffDurSec float64) {
	em.buffDmg = settingFloat(em.store, "event_buff_dmg", 0.25)
	em.buffUntil = t.Add(time.Duration(buffDurSec * float64(time.Second)))
}

// snapshotLocked — состояние ивента + баффа для рассылки (nil — нечего слать).
func (em *EventManager) snapshotLocked(now time.Time) *EventState {
	if em.cur == nil {
		return nil
	}
	s := *em.cur
	if em.buffUntil.After(now) {
		s.BuffFaction = factionChaos
		s.BuffDmg = em.buffDmg
		s.BuffLeft = em.buffUntil.Sub(now).Seconds()
	} else {
		s.BuffFaction = ""
		s.BuffDmg = 0
		s.BuffLeft = 0
	}
	return &s
}

// broadcastLocked — рассылка изменений клиентам своей локации
// (прогресс/таймер/бафф меняются каждую секунду, полная тишина — когда
// меняться нечему).
func (em *EventManager) broadcastLocked(now time.Time) {
	snap := em.snapshotLocked(now)
	key := ""
	if snap != nil {
		if b, err := json.Marshal(snap); err == nil {
			key = string(b)
		}
	}
	if key == em.lastJSON {
		return
	}
	em.lastJSON = key
	if snap == nil {
		return
	}
	em.hub.broadcastEventFiltered(em.location, snap)
}

// sendTo — текущее состояние ивента одному клиенту при входе в мир.
// Чужой локации (не em.location) шлём пустое событие — сброс состояния.
func (em *EventManager) sendTo(c *Client) {
	em.mu.Lock()
	snap := em.snapshotLocked(time.Now())
	em.mu.Unlock()
	if c.getLoc() != em.location {
		snap = nil
	} else if snap != nil && c.inForest() {
		cp := *snap
		cp.BuffFaction = ""
		cp.BuffDmg = 0
		cp.BuffLeft = 0
		snap = &cp
	}
	trySend(c, Message{Type: "event", Event: snap})
}

// sysYell — КРИК НА ВСЮ КАРТУ (yell=true): клиенты показывают красную строку
// в чате и облачко с репликой над источником. Рассылка ТОЛЬКО своей локации
// (em.location): тексты босса не должны появляться в других локациях мира.
// source — ID существа (мир-босс) для облачка; "" — без облачка (система).
func (em *EventManager) sysYell(nick, text, source string) {
	em.hub.broadcastLocation(em.location, Message{
		Type: "chat", ID: "system", Nick: nick, Text: text,
		Yell: true, Source: source, TS: time.Now().UnixMilli(),
	})
}

// intervalSec — пауза между ивентами из настроек (кэш 5 сек; PUT действует
// на лету, но на каждый тик запрос в БД не шлём).
func (em *EventManager) intervalSec() float64 {
	if time.Since(em.setAt) > 5*time.Second {
		em.interval = settingFloat(em.store, "event_interval", 180)
		em.setAt = time.Now()
	}
	return em.interval
}

// settingFloat — числовая настройка из хранилища с дефолтом (nil-безопасно).
func settingFloat(store Storage, key string, def float64) float64 {
	if store == nil {
		return def
	}
	raw, err := store.GetSettings()
	if err != nil {
		return def
	}
	if s, ok := raw[key]; ok {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	}
	return def
}

// corpseSeconds — сколько секунд труп монстра остаётся на карте (настройки
// corpse_* из БД по rarity: normal/rare/elite=босс). Дефолты — из реестра
// settingDefs; nil-хранилище безопасно.
func corpseSeconds(store Storage, rarity string) float64 {
	key := "corpse_normal"
	switch rarity {
	case "rare":
		key = "corpse_rare"
	case "elite", "boss":
		key = "corpse_boss"
	}
	def := 10.0
	if d, ok := defByKey(key); ok {
		def = d.Default
	}
	return settingFloat(store, key, def)
}

// defaultEventSites — сид площадок ивентов (где они происходят): три ритуала,
// одна огневой поддержки и две точки мир-босса. Идемпотентно по ID —
// админские строки не трогает.
// interval_sec — кулдаун площадки после финиша (у босса дольше: он редкий);
// у босса radius 0 (круга обряда нет, на карте — красный ромб площадки).
// Точки вне озера (-60,55,r28) и вне полосы баз (|z| >= 86).
var defaultEventSites = []EventSite{
	{ID: "site_ritual_warp", Kind: ritualKind, Name: "ВАРП-РИФТ",
		X: -130, Z: 0, Radius: 12, IntervalSec: 180, Enabled: true},
	{ID: "site_ritual_temple", Kind: ritualKind, Name: "РУИНЫ ХРАМА",
		X: -80, Z: -40, Radius: 12, IntervalSec: 180, Enabled: true},
	{ID: "site_ritual_mech", Kind: ritualKind, Name: "ШАХТЫ МЕХАНИКУСА",
		X: -95, Z: 45, Radius: 12, IntervalSec: 180, Enabled: true},
	{ID: "site_bombing_front", Kind: bombingKind, Name: "ПЕРЕДОВОЙ ПУНКТ ПОДДЕРЖКИ",
		X: 75, Z: 45, Radius: 12, IntervalSec: 300, Enabled: true},
	{ID: "site_boss_west", Kind: bossKind, Name: "ЗАПАДНАЯ ПУСТОШЬ",
		X: -95, Z: 70, Radius: 0, IntervalSec: 600, Enabled: true},
	{ID: "site_boss_east", Kind: bossKind, Name: "ВОСТОЧНАЯ ГРЯДА",
		X: 90, Z: -55, Radius: 0, IntervalSec: 600, Enabled: true},
	{ID: "site_capture_center", Kind: captureKind, Name: "ЦЕНТР ПОЛЯ",
		X: 0, Z: 0, Radius: 5, IntervalSec: 0, Enabled: true},
}

// seedEventSites — сид площадок ивентов в БД (идемпотентно по ID).
func seedEventSites(store Storage) {
	if store == nil {
		return
	}
	have := map[string]bool{}
	sites, err := store.EventSites()
	if err != nil {
		log.Printf("ивенты: чтение площадок для сида: %v", err)
		return
	}
	for _, s := range sites {
		have[s.ID] = true
	}
	seeded := 0
	for i := range defaultEventSites {
		if have[defaultEventSites[i].ID] {
			continue
		}
		s := defaultEventSites[i]
		if err := store.CreateEventSite(&s); err == nil {
			seeded++
		} else if err != ErrExists {
			log.Printf("ивенты: сид площадки %s: %v", s.ID, err)
		}
	}
	if seeded > 0 {
		log.Printf("ивенты: площадок добавлено в БД: %d", seeded)
	}
}

// apiEvents — площадки мировых ивентов: GET /api/events (WoW-стиль: фиксированные
// записи «где бывают ивенты» + их текущее состояние; новые строки не плодятся).
func apiEvents(store Storage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sites, err := store.EventSites()
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"sites": sites})
	}
}
