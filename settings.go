// Игровые настройки MMO: таблица settings в БД (ключ -> значение).
//
//	GET  /api/settings                      -> {settings:{key:float}, defs:[...]} (публично)
//	PUT  /api/settings  {token, settings:{key:value}} -> {ok} (нужен токен аккаунта)
//
// Дефолты досеиваются в БД при старте, диапазоны значений валидируются
// на сервере. Клиент тянет значения через GET и применяет в геймплее
// (см. Scripts/game_config.gd — там же локальный кэш для офлайна).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
)

// settingDef — описание одной настройки: ключ, дефолт, диапазон, подпись.
type settingDef struct {
	Key     string
	Default float64
	Min     float64
	Max     float64
	Desc    string
}

// settingDefs — реестр настроек.
// Клиентские DEFAULTS в Scripts/game_config.gd должны совпадать с этим списком.
var settingDefs = []settingDef{
	{"xp_rate", 1.0, 0.1, 10.0, "множитель получаемого опыта"},
	{"capture_time", 8.0, 1.0, 60.0, "секунд на захват точки"},
	{"capture_bonus_dmg", 0.1, 0.0, 1.0, "прирост урона фракции за захваченную точку"},
	{"capture_bonus_regen", 1.0, 0.0, 20.0, "регенерация HP/с фракции за захваченную точку"},
	{"respawn_time", 25.0, 1.0, 300.0, "время респавна врагов, сек"},
	{"event_interval", 180.0, 30.0, 3600.0, "пауза между ивентами карты, сек"},
	{"event_duration", 120.0, 30.0, 600.0, "длительность ритуала культистов, сек"},
	{"event_buff_duration", 300.0, 30.0, 3600.0, "длительность баффа после ритуала, сек"},
	{"event_buff_dmg", 0.25, 0.05, 2.0, "прирост урона Силам Хауса после ритуала"},
	{"boss_duration", 420.0, 60.0, 1800.0, "сколько секунд мир-босс держится на карте"},
	{"boss_yell_every", 25.0, 5.0, 300.0, "период КРИКОВ босса на всю карту, сек"},
	{"corpse_normal", 10.0, 0.0, 600.0, "сколько секунд лежит труп обычного моба, сек"},
	{"corpse_rare", 20.0, 0.0, 600.0, "сколько секунд лежит труп редкого моба, сек"},
	{"corpse_boss", 60.0, 0.0, 600.0, "сколько секунд лежит труп элитного моба/босса, сек"},
	{"day_length_sec", 86400.0, 60.0, 864000.0, "длительность игровых суток, сек (86400 = реальные сутки; 1440 = 24 мин, как в WoW)"},
	{"blizzard_interval", 900.0, 60.0, 7200.0, "пауза между метелями, сек"},
	{"blizzard_duration", 180.0, 30.0, 1800.0, "длительность метели, сек"},
	{"blizzard_chance", 0.25, 0.0, 1.0, "шанс, что после паузы начнётся метель"},
	{"snow_interval", 420.0, 60.0, 7200.0, "пауза между лёгкими снегопадами, сек"},
	{"snow_duration", 150.0, 30.0, 1800.0, "длительность лёгкого снегопада без бури, сек"},
	{"snow_chance", 0.45, 0.0, 1.0, "шанс, что после паузы пойдёт лёгкий снег"},
}

// settingView — публичное представление настройки (описание + текущее значение).
type settingView struct {
	Key   string  `json:"key"`
	Value float64 `json:"value"`
	Min   float64 `json:"min"`
	Max   float64 `json:"max"`
	Desc  string  `json:"desc"`
}

func defByKey(key string) (*settingDef, bool) {
	for i := range settingDefs {
		if settingDefs[i].Key == key {
			return &settingDefs[i], true
		}
	}
	return nil, false
}

// seedSettings — досеивает дефолты для отсутствующих ключей (идемпотентно).
func seedSettings(store Storage) {
	cur, err := store.GetSettings()
	if err != nil {
		log.Printf("настройки: чтение не удалось (%v) — сид пропущен", err)
		return
	}
	seeded := 0
	for _, d := range settingDefs {
		if _, ok := cur[d.Key]; ok {
			continue
		}
		if err := store.SetSetting(d.Key, strconv.FormatFloat(d.Default, 'g', -1, 64)); err != nil {
			log.Printf("настройки: сид %s: %v", d.Key, err)
			continue
		}
		seeded++
	}
	if seeded > 0 {
		log.Printf("настройки: в БД добавлено значений по умолчанию: %d", seeded)
	}
}

// apiGetSettings — публичная выдача текущих значений всех настроек.
func apiGetSettings(store Storage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := store.GetSettings()
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		out := make(map[string]float64, len(settingDefs))
		defs := make([]settingView, 0, len(settingDefs))
		for _, d := range settingDefs {
			v := d.Default
			if s, ok := raw[d.Key]; ok {
				if f, err := strconv.ParseFloat(s, 64); err == nil {
					v = f
				}
			}
			out[d.Key] = v
			defs = append(defs, settingView{
				Key: d.Key, Value: v, Min: d.Min, Max: d.Max, Desc: d.Desc,
			})
		}
		writeJSON(w, 200, map[string]any{"settings": out, "defs": defs})
	}
}

// apiPutSettings — изменение настроек (нужен токен залогиненного аккаунта;
// для прототипа доступно любому аккаунту, в проде — роль админа).
// Значения принимаются числом или строкой. Неизвестный ключ или выход за
// диапазон -> 400; все значения валидируются до записи (всё или ничего).
func apiPutSettings(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token    string                     `json:"token"`
			Settings map[string]json.RawMessage `json:"settings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		if _, ok := sess.account(req.Token); !ok {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		if len(req.Settings) == 0 {
			writeJSON(w, 400, map[string]any{"error": "нет настроек"})
			return
		}
		parsed := make(map[string]string, len(req.Settings))
		for key, raw := range req.Settings {
			d, ok := defByKey(key)
			if !ok {
				writeJSON(w, 400, map[string]any{"error": "неизвестная настройка: " + key})
				return
			}
			f, err := parseJSONFloat(raw)
			if err != nil {
				writeJSON(w, 400, map[string]any{
					"error": fmt.Sprintf("%s: значение должно быть числом", key)})
				return
			}
			if f < d.Min || f > d.Max {
				writeJSON(w, 400, map[string]any{
					"error": fmt.Sprintf("%s: значение вне диапазона [%g, %g]", key, d.Min, d.Max)})
				return
			}
			parsed[key] = strconv.FormatFloat(f, 'g', -1, 64)
		}
		for k, v := range parsed {
			if err := store.SetSetting(k, v); err != nil {
				writeJSON(w, 500, map[string]any{"error": err.Error()})
				return
			}
		}
		log.Printf("настройки обновлены: %v", parsed)
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

// parseJSONFloat — число из JSON-фрагмента (12.5 либо "12.5").
func parseJSONFloat(raw json.RawMessage) (float64, error) {
	if string(raw) == "null" {
		return 0, errors.New("null вместо числа")
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strconv.ParseFloat(s, 64)
	}
	return 0, errors.New("не число")
}
