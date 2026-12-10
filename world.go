package main

// Мировое состояние: время суток и погода.
//
// Время суток — серверное и общее для всех игроков (как в WoW): сервер
// держит «якорь» (доля суток + момент времени) и рассылает снимок.
// Клиент интерполирует время между снимками, поэтому у всех одинаковые
// «часы» и одинаковый свет, даже если кто-то переподключился.
//
// Погода — метель: накрывает локацию целиком на несколько минут и
// видна ВСЕМ игрокам (рассылка идёт всем клиентам, клиент сам решает,
// показывать ли бурь в своей локации — в Кузне «Горн» её нет).

import (
	"encoding/json"
	"math"
	"math/rand"
	"sync"
	"time"
)

// Фазы суток (совпадают с клиентскими — см. Scripts/world_time.gd).
const (
	PHASE_NIGHT = "night"
	PHASE_DAWN  = "dawn"
	PHASE_DAY   = "day"
	PHASE_DUSK  = "dusk"
)

// WorldState — снимок мирового состояния для клиентов (wire JSON).
type WorldState struct {
	TimeOfDay   float64 `json:"time_of_day"`            // 0..1 (0 = полночь, 0.5 = полдень)
	Day         int     `json:"day"`                    // номер игровых суток
	DayLength   float64 `json:"day_length"`             // длительность суток, сек
	Phase       string  `json:"phase"`                  // night | dawn | day | dusk
	Hour        float64 `json:"hour"`                   // час игровых суток (0..24)
	Weather     string  `json:"weather,omitempty"`      // "" | "blizzard"
	WeatherLeft float64 `json:"weather_left,omitempty"` // осталось секунд метели
	Intensity   float64 `json:"intensity,omitempty"`    // сила бура 0..1
	ServerTime  int64   `json:"server_time"`            // unix-секунды (якорь интерполяции)
}

// WorldManager — время суток и погода мира.
type WorldManager struct {
	hub   *Hub
	store Storage

	mu sync.RWMutex
	// cur — снимок; TimeOfDay в нём — доля суток НА МОМЕНТ ЯКОРЯ.
	// Фактическое время = timeOfDayLocked(now) = mod(cur.TimeOfDay +
	// (now-anchor)/length). Якорь двигается только при переходе через
	// полночь (и при смене длительности цикла) — иначе время шло бы
	// вдвое быстрее: тик прибавлял бы к cur уже посчитанное время.
	cur    WorldState
	anchor time.Time
	// lastTod — предыдущее фактическое значение: нужно, чтобы поймать
	// переход через полночь (tod стал меньше предыдущего).
	lastTod float64

	weatherLeft      float64
	weatherDuration  float64
	weatherInterval  float64
	nextWeatherCheck time.Time
	setAt            time.Time
	dayLength        float64

	lastSend time.Time
	lastJSON string
}

// newWorldManager — создаёт менеджер мирового времени и погоды.
//
// Игровое время по умолчанию ИДЁТ ПО РЕАЛЬНОМУ ВРЕМЕНИ СУТОК: доля
// суток берётся из локальных часов сервера, а длина цикла равна суткам
// (day_length_sec = 86400). Ускорить цикл (как в WoW — укороченные игровые
// сутки) можно настройкой day_length_sec: 1440 — 24 минуты на сутки,
// 3600 — час на сутки.
func newWorldManager(hub *Hub, store Storage) *WorldManager {
	now := time.Now()
	// Доля суток по локальным часам сервера.
	hours := float64(now.Hour()) + float64(now.Minute())/60.0 + float64(now.Second())/3600.0
	tod := hours / 24.0
	length := settingFloat(store, "day_length_sec", 86400)
	if length < 60 {
		length = 60
	}
	wm := &WorldManager{
		hub:   hub,
		store: store,
		anchor: now,
		cur: WorldState{
			TimeOfDay: tod,
			Day:       1,
			DayLength: length,
			Phase:     phaseOf(tod),
			Hour:      tod * 24,
		},
		lastTod:        tod,
		dayLength:     length,
		nextWeatherCheck: now.Add(3 * time.Minute),
	}
	return wm
}

// run — тик раз в секунду: пересчёт времени, ход погоды, рассылка.
func (wm *WorldManager) run() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		wm.tick(time.Now())
	}
}

// phaseOf — фаза суток по доле (0 = полночь).
func phaseOf(tod float64) string {
	switch {
	case tod < 0.25 || tod >= 0.79:
		return PHASE_NIGHT
	case tod < 0.33:
		return PHASE_DAWN
	case tod < 0.71:
		return PHASE_DAY
	default:
		return PHASE_DUSK
	}
}

// timeOfDayLocked — текущая доля суток (интерполяция от якоря).
func (wm *WorldManager) timeOfDayLocked(now time.Time) float64 {
	length := wm.dayLength
	if length <= 1 {
		length = 1200
	}
	elapsed := now.Sub(wm.anchor).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	return math.Mod(wm.cur.TimeOfDay+elapsed/length, 1.0)
}

// syncDayLengthLocked — привести длительность цикла к настройке, не сдвигая
// текущее время суток (иначе смена настройки «прыгала» бы часами).
func (wm *WorldManager) syncDayLengthLocked(now time.Time) {
	if time.Since(wm.setAt) > 5*time.Second {
		wm.dayLength = settingFloat(wm.store, "day_length_sec", 86400)
		if wm.dayLength < 60 {
			wm.dayLength = 60
		}
		wm.setAt = now
	}
	if wm.dayLength == wm.cur.DayLength {
		return
	}
	// Считаем текущую долю суток по СТАРОЙ длине и только потом меняем
	// длину и переставляем якорь.
	old := wm.cur.DayLength
	if old <= 1 {
		old = 1200
	}
	elapsed := now.Sub(wm.anchor).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	wm.cur.TimeOfDay = math.Mod(wm.cur.TimeOfDay+elapsed/old, 1.0)
	wm.anchor = now
	wm.cur.DayLength = wm.dayLength
	wm.lastTod = wm.cur.TimeOfDay
}

// tick — шаг мирового времени (раз в секунду).
func (wm *WorldManager) tick(now time.Time) {
	wm.mu.Lock()
	wm.syncDayLengthLocked(now)
	tod := wm.timeOfDayLocked(now)
	if tod < wm.lastTod {
		// Переход через полночь: запоминаем новую долю в якоре и двигаем
		// якорь на «сейчас» — дальше время снова идёт линейно.
		wm.cur.Day++
		wm.cur.TimeOfDay = tod
		wm.anchor = now
	}
	wm.lastTod = tod
	// Клиенту уходит ФАКТИЧЕСКОЕ время (в cur — доля на момент якоря).
	wm.cur.Hour = tod * 24
	wm.cur.Phase = phaseOf(tod)
	wm.cur.ServerTime = now.Unix()
	wm.stepWeatherLocked(now)
	snap := wm.cur
	snap.TimeOfDay = tod
	wm.mu.Unlock()
	wm.broadcast(snap, now)
}

// stepWeatherLocked — ход метели: накрывает карту на blizzard_duration,
// затем стихает; новая буря может начаться через blizzard_interval.
func (wm *WorldManager) stepWeatherLocked(now time.Time) {
	if wm.cur.Weather != "" {
		wm.weatherLeft -= 1.0
		if wm.weatherLeft <= 0 {
			wm.cur.Weather = ""
			wm.cur.WeatherLeft = 0
			wm.cur.Intensity = 0
			interval := wm.weatherInterval
			if interval <= 0 {
				interval = settingFloat(wm.store, "blizzard_interval", 900)
			}
			wm.nextWeatherCheck = now.Add(time.Duration(interval) * time.Second)
			return
		}
		wm.cur.WeatherLeft = wm.weatherLeft
		// Сила бура «дышит»: нарастает к середине и стихает к концу.
		half := wm.weatherDuration / 2
		k := 1.0
		if half > 0 {
			k = (wm.weatherDuration - wm.weatherLeft) / half
		}
		if k > 1 {
			k = 2 - k
		}
		if k < 0 {
			k = 0
		}
		wm.cur.Intensity = math.Max(0.15, k)
		return
	}
	if now.Before(wm.nextWeatherCheck) {
		return
	}
	// Лёгкий снег идёт чаще бури, но без ветра/тумана. Оба шанса и паузы
	// задаются настройками в БД (snow_* / blizzard_*).
	roll := rand.Float64()
	if snowChance := settingFloat(wm.store, "snow_chance", 0.45); snowChance > 0 && roll < snowChance {
		wm.startWeather("snow",
			settingFloat(wm.store, "snow_duration", 150),
			settingFloat(wm.store, "snow_interval", 420))
		return
	}
	roll -= settingFloat(wm.store, "snow_chance", 0.45)
	chance := settingFloat(wm.store, "blizzard_chance", 0.25)
	if chance <= 0 || roll > chance {
		return // пауза прошла — погода ясная
	}
	wm.startWeather("blizzard",
		settingFloat(wm.store, "blizzard_duration", 180),
		settingFloat(wm.store, "blizzard_interval", 900))
}

// startWeather — включить погоду (snow — лёгкий снег, blizzard — метель).
func (wm *WorldManager) startWeather(kind string, duration, interval float64) {
	if duration < 10 {
		duration = 10
	}
	if interval < 60 {
		interval = 60
	}
	wm.weatherDuration = duration
	wm.weatherInterval = interval
	wm.weatherLeft = duration
	wm.cur.Weather = kind
	wm.cur.WeatherLeft = duration
	wm.cur.Intensity = 0.2
}

// broadcast — рассылка снимка. Время шлём раз в 5 секунд (клиент
// интерполирует), смену погоды — сразу.
func (wm *WorldManager) broadcast(snap WorldState, now time.Time) {
	b, err := json.Marshal(snap)
	if err != nil {
		return
	}
	key := string(b)
	wm.mu.Lock()
	weatherChanged := wm.lastJSON == "" || jsonWeather(wm.lastJSON) != jsonWeather(key)
	tooSoon := now.Sub(wm.lastSend) < 5*time.Second
	same := key == wm.lastJSON
	if !same {
		wm.lastJSON = key
	}
	if !weatherChanged && (tooSoon || same) {
		wm.mu.Unlock()
		return
	}
	wm.lastSend = now
	wm.mu.Unlock()
	wm.hub.broadcastWorldFiltered(snap)
}

// jsonWeather — быстрое извлечение поля weather из JSON-снимка (для
// сравнения «погода изменилась?»).
func jsonWeather(s string) string {
	const key = "\"weather\":\""
	i := indexOf(s, key)
	if i < 0 {
		return ""
	}
	j := indexOf(s[i+len(key):], "\"")
	if j < 0 {
		return ""
	}
	return s[i+len(key):][:j]
}

// indexOf — простой поиск подстроки (строки короткие, аллокация не важна).
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// sendTo — снимок мирового состояния для вошедшего игрока.
func (wm *WorldManager) sendTo(c *Client) {
	if c == nil {
		return
	}
	wm.mu.Lock()
	snap := wm.cur
	snap.TimeOfDay = wm.timeOfDayLocked(time.Now())
	snap.Hour = snap.TimeOfDay * 24
	snap.Phase = phaseOf(snap.TimeOfDay)
	wm.mu.Unlock()
	if c.inForest() {
		snap.Weather = ""
		snap.WeatherLeft = 0
		snap.Intensity = 0
	}
	trySend(c, Message{Type: "world", World: &snap})
}
