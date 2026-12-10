// Авторизация и персонажи MMO: REST-эндпоинты поверх Storage.
//
//	POST /api/register        {login,password}            -> {token} (создаёт аккаунт)
//	POST /api/login           {login,password}            -> {token} (или 401)
//	GET  /api/character?token=...                          -> {has_character, character?}
//	POST /api/character        {token,name,faction,class_id,armor_color} -> {ok} (или 409)
//	GET  /api/characters?token=...                         -> {characters:[...], selected_id}
//	POST /api/characters       {token,character_id}        -> {ok} (выбор персонажа)
//	PUT  /api/character        {token,level,xp,captures,class_id}         -> {ok}
//
// Токен — случайная hex-строка, живёт в памяти процесса (сессии MMO-сервера).
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
)

// accountRef — привязка сессии к аккаунту и выбранному персонажу.
type accountRef struct {
	id     int64
	role   int   // 1 = игрок, 2 = ГМ
	charID int64 // id активного персонажа (0 = ещё не выбран)
}

// sessions — токен -> аккаунт (id + роль).
type sessions struct {
	mu sync.Mutex
	m  map[string]accountRef
}

func newSessions() *sessions {
	return &sessions{m: make(map[string]accountRef)}
}

func (s *sessions) create(accountID int64, role int) string {
	b := make([]byte, 24)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.m[tok] = accountRef{id: accountID, role: role}
	s.mu.Unlock()
	return tok
}

func (s *sessions) account(tok string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.m[tok]
	return ref.id, ok
}

// accountRole — (id, роль, ок) для проверки ГМ-прав.
func (s *sessions) accountRole(tok string) (int64, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.m[tok]
	return ref.id, ref.role, ok
}

// selectCharacter — запомнить выбранного персонажа для токена.
func (s *sessions) selectCharacter(tok string, charID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.m[tok]
	if !ok {
		return false
	}
	ref.charID = charID
	s.m[tok] = ref
	return true
}

// character — (accountID, charID, ok): активный персонаж токена. Если выбор
// ещё не делан (старый клиент/токен), берём первого персонажа аккаунта —
// это сохраняет совместимость с исходным поведением «один персонаж на аккаунт».
func (s *sessions) character(tok string, store Storage) (int64, int64, bool) {
	s.mu.Lock()
	ref, ok := s.m[tok]
	s.mu.Unlock()
	if !ok {
		return 0, 0, false
	}
	if ref.charID != 0 || store == nil {
		return ref.id, ref.charID, true
	}
	chars, err := store.ListCharacters(ref.id)
	if err != nil || len(chars) == 0 {
		return ref.id, 0, true
	}
	s.selectCharacter(tok, chars[0].ID)
	return ref.id, chars[0].ID, true
}

// writeJSON — ответ с кодом и JSON-телом.
func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

// apiRegister — создание аккаунта (логин/пароль как в WoW).
func apiRegister(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Login    string `json:"login"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		if len(req.Login) < 3 || len(req.Password) < 3 {
			writeJSON(w, 400, map[string]any{"error": "логин и пароль — минимум 3 символа"})
			return
		}
		hash, err := HashPassword(req.Password)
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": "hash error"})
			return
		}
		id, err := store.CreateAccount(req.Login, hash)
		if err != nil {
			if errors.Is(err, ErrExists) {
				writeJSON(w, 409, map[string]any{"error": "логин уже занят"})
				return
			}
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		log.Printf("account registered: %s (#%d)", req.Login, id)
		writeJSON(w, 200, map[string]any{
			"token": sess.create(id, 1), "login": req.Login, "role": 1,
		})
	}
}

// apiLogin — вход по логину/паролю.
func apiLogin(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Login    string `json:"login"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		id, hash, role, err := store.GetAccountByLogin(req.Login)
		if err != nil || !CheckPassword(hash, req.Password) {
			writeJSON(w, 401, map[string]any{"error": "неверный логин или пароль"})
			return
		}
		log.Printf("account login: %s (#%d, role=%d)", req.Login, id, role)
		writeJSON(w, 200, map[string]any{
			"token": sess.create(id, role), "login": req.Login, "role": role,
		})
	}
}

// characterPayload — данные персонажа для REST: talents/quests/inventory как
// объекты (не строки) — клиент применяет их напрямую.
func characterPayload(store Storage, ch *Character, questsState string) map[string]any {
	talents := map[string]map[string]int{}
	if ch.Talents != "" && ch.Talents != "{}" {
		_ = json.Unmarshal([]byte(ch.Talents), &talents)
	}
	quests := map[string]any{"active": map[string]any{}, "done": []string{}}
	if questsState != "" && questsState != "{}" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(questsState), &parsed); err == nil {
			quests = parsed
		}
	}
	// Инвентарь (сумки/золото/экипировка) — источник истины item_instance +
	// character_inventory. characters.inventory хранит только gold/ammo.
	inventory := map[string]any{"gold": 0, "bags": []any{}, "equipped": map[string]any{}}
	if store != nil {
		if st, err := store.LoadInventory(ch.ID); err == nil {
			inventory = st.ClientDict()
		} else if ch.Inventory != "" && ch.Inventory != "{}" {
			inventory = ParseLegacyInventoryJSON(ch.Inventory).ClientDict()
		}
	} else if ch.Inventory != "" && ch.Inventory != "{}" {
		inventory = ParseLegacyInventoryJSON(ch.Inventory).ClientDict()
	}
	// Состояние боя на момент выхода (HP/мана/патроны/труп) — клиент
	// восстанавливает его при следующем входе. Отдаём объектом, не строкой.
	var session any = map[string]any{}
	if ch.SessionState != "" && ch.SessionState != "{}" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(ch.SessionState), &parsed); err == nil {
			session = parsed
		}
	}
	return map[string]any{
		"id": ch.ID, "account_id": ch.AccountID, "name": ch.Name, "faction": ch.Faction,
		"class_id": ch.ClassID, "armor_color": ch.ArmorColor,
		"subfaction": ch.SubFaction, "model_path": ch.ModelPath,
		"level": ch.Level, "xp": ch.XP, "captures": ch.Captures,
		"talents": talents, "quests": quests, "inventory": inventory,
		"ammo": ch.Ammo,
		"pos_x": ch.PosX, "pos_y": ch.PosY, "pos_z": ch.PosZ,
		"pos_yaw": ch.PosYaw, "has_pos": ch.HasPos,
		"session_state": session,
	}
}

// apiGetCharacter — данные персонажа по токену.
func apiGetCharacter(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, charID, ok := sess.character(r.URL.Query().Get("token"), store)
		if !ok || charID == 0 {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		ch, err := store.GetCharacter(charID)
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, 200, map[string]any{"has_character": false})
			return
		}
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		// Квесты персонажа читаются из player_quests (таблица player_quests).
		questsState := ""
		if qs, qerr := store.GetQuestState(charID); qerr == nil {
			questsState = qs
		}
		writeJSON(w, 200, map[string]any{"has_character": true, "character": characterPayload(store, ch, questsState)})
	}
}

// apiListCharacters — список персонажей аккаунта (экран выбора после логина).
// Отвечает {"characters":[…]} — каждый объект в формате characterPayload.
func apiListCharacters(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		accountID, ok := sess.account(r.URL.Query().Get("token"))
		if !ok {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		chars, err := store.ListCharacters(accountID)
		if err != nil {
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		_, selectedID, _ := sess.character(r.URL.Query().Get("token"), store)
		out := make([]map[string]any, 0, len(chars))
		for _, ch := range chars {
			quests := ""
			if qs, qerr := store.GetQuestState(ch.ID); qerr == nil {
				quests = qs
			}
			payload := characterPayload(store, ch, quests)
			payload["selected"] = ch.ID == selectedID
			out = append(out, payload)
		}
		writeJSON(w, 200, map[string]any{"characters": out, "selected_id": selectedID})
	}
}

// apiSelectCharacter — выбрать активного персонажа для токена.
// Тело: {"token":"…","character_id":123}. Персонаж должен принадлежать аккаунту.
func apiSelectCharacter(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token       string `json:"token"`
			CharacterID int64  `json:"character_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		accountID, ok := sess.account(req.Token)
		if !ok {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		ch, err := store.GetCharacter(req.CharacterID)
		if err != nil || ch.AccountID != accountID {
			writeJSON(w, 404, map[string]any{"error": "персонаж не найден"})
			return
		}
		sess.selectCharacter(req.Token, ch.ID)
		writeJSON(w, 200, map[string]any{"ok": true, "character_id": ch.ID})
	}
}

// apiCreateCharacter — создание персонажа (фракция + класс + кастомизация).
func apiCreateCharacter(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token      string `json:"token"`
			Name       string `json:"name"`
			Faction    string `json:"faction"`
			ClassID    string `json:"class_id"`
			ArmorColor string `json:"armor_color"`
			SubFaction string `json:"subfaction"`
			ModelPath  string `json:"model_path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		id, ok := sess.account(req.Token)
		if !ok {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		validFaction := req.Faction == "sm" || req.Faction == "chaos"
		if len(req.Name) < 2 || !validFaction {
			writeJSON(w, 400, map[string]any{"error": "имя/фракция некорректны"})
			return
		}
		// Один аккаунт может иметь несколько персонажей; ограничиваем только их число.
		if chars, err := store.ListCharacters(id); err == nil && len(chars) >= 12 {
			writeJSON(w, 409, map[string]any{"error": "слишком много персонажей на аккаунте"})
			return
		}
		ch := &Character{
			AccountID: id, Name: req.Name, Faction: req.Faction,
			ClassID: req.ClassID, ArmorColor: req.ArmorColor,
			SubFaction: req.SubFaction, ModelPath: req.ModelPath,
			Level: 1, XP: 0, Captures: 0, Talents: "{}", Quests: "{}",
			Inventory: "{}", Ammo: 0,
		}
		if err := store.CreateCharacter(ch); err != nil {
			if errors.Is(err, ErrExists) {
				writeJSON(w, 409, map[string]any{"error": "имя персонажа занято"})
				return
			}
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		// Новый персонаж становится активным для этого токена.
		sess.selectCharacter(req.Token, ch.ID)
		// Стартовый лут (серверная авторитативная генерация).
		starterInventory := generateStarterInventory(req.Faction, req.ClassID)
		if starterInventory != "" {
			st := ParseLegacyInventoryJSON(starterInventory)
			if _, err := store.SyncInventory(ch.ID, st, req.ClassID, req.Faction); err != nil {
				log.Printf("starter inventory save failed for character #%d: %v", ch.ID, err)
			}
			ch.Inventory = st.LegacyJSON()
		}
		log.Printf("character created: %q (%s/%s) for account #%d (char #%d)",
			ch.Name, ch.Faction, ch.ClassID, id, ch.ID)
		writeJSON(w, 200, map[string]any{"ok": true, "character": characterPayload(store, ch, "{}")})
	}
}

// apiSaveTalents — сохранение талантов персонажа в БД.
// Тело: {"token": "...", "talents": {"tactical": {"iron_will": 2}}}.
// Сервер санитит данные: ранг 0..5 за талант, не больше 60 очков суммарно.
func apiSaveTalents(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token   string                    `json:"token"`
			Talents map[string]map[string]int `json:"talents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		_, charID, ok := sess.character(req.Token, store)
		if !ok || charID == 0 {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		total := 0
		for _, perClass := range req.Talents {
			for _, rank := range perClass {
				if rank < 0 || rank > 5 {
					writeJSON(w, 400, map[string]any{"error": "ранг таланта вне 0..5"})
					return
				}
				total += rank
			}
		}
		if total > 60 {
			writeJSON(w, 400, map[string]any{"error": "слишком много вложенных очков"})
			return
		}
		raw := "{}"
		if len(req.Talents) > 0 {
			b, err := json.Marshal(req.Talents)
			if err != nil {
				writeJSON(w, 400, map[string]any{"error": "talents некорректны"})
				return
			}
			raw = string(b)
		}
		if err := store.SaveTalents(charID, raw); err != nil {
			if errors.Is(err, ErrNotFound) {
				writeJSON(w, 404, map[string]any{"error": "нет персонажа"})
				return
			}
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		log.Printf("talents saved: char #%d (%d очков)", charID, total)
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

// apiSaveProgression — сохранение прогрессии (уровень/опыт/класс/захваты).
func apiSaveProgression(store Storage, sess *sessions, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token    string `json:"token"`
			Level    int    `json:"level"`
			XP       int    `json:"xp"`
			Captures int    `json:"captures"`
			ClassID  string `json:"class_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		_, charID, ok := sess.character(req.Token, store)
		if !ok || charID == 0 {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		if err := store.SaveProgression(charID, req.Level, req.XP, req.Captures, req.ClassID); err != nil {
			if errors.Is(err, ErrNotFound) {
				writeJSON(w, 404, map[string]any{"error": "нет персонажа"})
				return
			}
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		// Уровень онлайн-персонажа — серверный (для агро мобов).
		if hub != nil {
			hub.setLevelForCharacter(charID, req.Level)
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

// apiSaveInventory — сохранение инвентаря персонажа (задача «сумки, деньги и
// всё, что связано с игроком, — в БД»). Тело:
// {"token":"...","inventory":{gold,ammo,bags:[{id,count,instance_id}|null],
//  equipped:{slot:id},"equipped_instances":{slot:id}}}.
// Сервер сверяет снимок с item_instance/character_inventory в транзакции и
// возвращает каноническое состояние с реальными instance_id.
func apiSaveInventory(store Storage, sess *sessions, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token     string          `json:"token"`
			Inventory json.RawMessage `json:"inventory"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		_, charID, ok := sess.character(req.Token, store)
		if !ok || charID == 0 {
			writeJSON(w, 401, map[string]any{"error": "bad token"})
			return
		}
		ch, err := store.GetCharacter(charID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeJSON(w, 404, map[string]any{"error": "нет персонажа"})
				return
			}
			writeJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		st := ParseLegacyInventoryJSON(string(req.Inventory))
		if st.Gold < 0 || st.Gold > 100_000_000 {
			writeJSON(w, 400, map[string]any{"error": "золото вне диапазона"})
			return
		}
		if st.Ammo < 0 || st.Ammo > 100_000_000 {
			writeJSON(w, 400, map[string]any{"error": "патроны вне диапазона"})
			return
		}
		saved, err := store.SyncInventory(charID, st, ch.ClassID, ch.Faction)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				writeJSON(w, 404, map[string]any{"error": "нет персонажа"})
			case errors.Is(err, ErrInventorySlot):
				writeJSON(w, 409, map[string]any{"error": "слот занят"})
			case errors.Is(err, ErrInventoryStack):
				writeJSON(w, 409, map[string]any{"error": "превышен размер стака"})
			case errors.Is(err, ErrInventoryEquip):
				writeJSON(w, 409, map[string]any{"error": "предмет нельзя надеть в этот слот"})
			case errors.Is(err, ErrInventoryItem):
				writeJSON(w, 409, map[string]any{"error": "неизвестный экземпляр предмета"})
			default:
				log.Printf("inventory sync failed: char #%d: %v", charID, err)
				writeJSON(w, 500, map[string]any{"error": err.Error()})
			}
			return
		}

		if hub != nil {
			hub.setEquippedForCharacter(charID, saved.LegacyJSON())
		}

		log.Printf("inventory saved: char #%d (gold=%d, ammo=%d, equipped=%d)",
			charID, saved.Gold, saved.Ammo, len(saved.Equipped))
		writeJSON(w, 200, map[string]any{"ok": true, "inventory": saved.ClientDict()})
	}
}

// strOf — значение JSON как строка ("" — не строка/пусто).
func strOf(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return ""
	}
}

// intOf — значение JSON как int (0 — не число).
func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

// starterLoot — стартовый лут по фракции и классу (серверная авторитативная логика).
var starterLoot = map[string]map[string][]struct {
	Item string
	Slot string
}{
	"sm": {
		"tactical": {{"bolter_gun_sm", "weapon"}, {"chainsword_sm", "secondary"}, {"power_armor_sm", "chest"}},
		"assault":  {{"chainsword_sm", "weapon"}, {"bolter_gun", "secondary"}, {"reinforced_plate", "chest"}},
		"devastator": {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"reinforced_plate", "chest"}},
		"apothecary": {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"flak_vest", "chest"}},
		"scout":      {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"flak_vest", "chest"}},
		"psyker":     {{"power_sword", "weapon"}, {"chainsword", "secondary"}, {"flak_vest", "chest"}},
	},
	"chaos": {
		"tactical": {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"chaos_power_armor", "chest"}},
		"assault":  {{"chainsword", "weapon"}, {"plasma_pistol_chaos", "secondary"}, {"chaos_plate", "chest"}},
		"devastator": {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"chaos_plate", "chest"}},
		"apothecary": {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"chaos_plate", "chest"}},
		"scout":      {{"bolter_gun", "weapon"}, {"chainsword", "secondary"}, {"flak_vest", "chest"}},
		"psyker":     {{"power_sword", "weapon"}, {"chainsword", "secondary"}, {"flak_vest", "chest"}},
	},
}

// armorPart — часть стартового набора: slug предмета и канонический слот.
type armorPart struct {
	Item string
	Slot string
}

// Стартовые наборы брони теперь классовые: defaultClassArmor из
// class_armor_starter.go (сгенерирован из server/class_armor.sql).

// generateStarterInventory — стартовый инвентарь по фракции и классу.
// Возвращает JSON-строку для SaveInventory.
func generateStarterInventory(faction, classID string) string {
	equipped := map[string]any{}
	bags := []any{}

	classLoot, ok := starterLoot[faction]
	if !ok {
		classLoot = starterLoot["sm"]
	}
	items, ok := classLoot[classID]
	if !ok {
		items = classLoot["tactical"]
	}

	bagIdx := 0
	for _, it := range items {
		switch it.Slot {
		case "weapon":
			equipped["weapon"] = it.Item
		case "secondary":
			equipped["secondary"] = it.Item
		case "chest":
			// Старая броня класса заменена базовым набором (см. ниже).
		default:
			if bagIdx < len(bags) {
				bags[bagIdx] = map[string]any{"id": it.Item, "count": 1}
			} else {
				bags = append(bags, map[string]any{"id": it.Item, "count": 1})
			}
			bagIdx++
		}
	}

	// Классовый набор брони: персонаж сразу одет в свою броню (части из БД).
	if byClass, ok := defaultClassArmor[faction]; ok {
		parts, ok := byClass[classID]
		if !ok {
			parts = byClass["tactical"]
		}
		for _, part := range parts {
			if _, ok := equipped[part.Slot]; !ok {
				equipped[part.Slot] = part.Item
			}
		}
	}

	// Гарантируем размер сумки 16 слотов
	for len(bags) < 16 {
		bags = append(bags, nil)
	}

	inv := map[string]any{
		"gold":     100,
		"bags":     bags,
		"equipped": equipped,
	}
	data, _ := json.Marshal(inv)
	return string(data)
}
