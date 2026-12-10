// Квесты MMO: таблица quest_definitions в БД (определения, read-only) +
// таблица player_quests (журнал прогресса игрока — единственное место динамики).
//
//	GET  /api/quests                       -> {quests:[...], npcs:{...}} (публично)
//	PUT  /api/quests  {token, quests:{active,done}} -> {ok} (прогресс персонажа)
//	GET  /api/character                                    -> квесты из player_quests
//
// Определения квестов живут ТОЛЬКО в БД — в Go-кода их нет:
//   - наполнение чистой базы — bootstrap в schema.sql (init_db.ps1,
//     идемпотентные INSERT ON CONFLICT DO NOTHING);
//   - правки и НОВЫЕ квесты — обычным SQL по таблице quests, без рестарта
//     и без пересборки сервера: клиент подтягивает их через GET /api/quests.
//
// Структура цепочек и порядка:
//   - npc_id     — ID квестодателя, назначается в инспекторе NPC (Scene/QuestNPC.tscn);
//   - sort_order — порядок квестов у одного NPC (диалог показывает по порядку);
//   - min_level  — уровень персонажа, с которого квест виден у NPC;
//   - prev_quest — предыдущий квест цепочки: пусто — первый, иначе ID
//     предыдущего (может лежать у другого NPC — цепочка пересекает
//     квестодателей: NPC B отдаёт квест, только когда квест A сдан).
package main

import (
	"encoding/json"
	"log"
	"math"
	"net/http"
)

// apiGetQuests — публичный список определений квестов (в порядке
// npc_id/sort_order). objectives/rewards отдаются распарсенными объектами.
func apiGetQuests(store Storage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		quests, err := store.Quests()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось получить квесты: " + err.Error()})
			return
		}
		out := make([]map[string]any, 0, len(quests))
		for _, q := range quests {
			var objectives any = []any{}
			var rewards any = map[string]any{}
			if q.Objectives != "" {
				if err := json.Unmarshal([]byte(q.Objectives), &objectives); err != nil {
					objectives = []any{}
				}
			}
			if q.Rewards != "" {
				if err := json.Unmarshal([]byte(q.Rewards), &rewards); err != nil {
					rewards = map[string]any{}
				}
			}
			out = append(out, map[string]any{
				"id":          q.ID,
				"npc_id":      q.NPCID,
				"sort_order":  q.SortOrder,
				"min_level":   q.MinLevel,
				"prev_quest":  q.PrevQuest,
				"name":        q.Name,
				"description": q.Description,
				"objectives":  objectives,
				"rewards":     rewards,
			})
		}
		// Данные квестодателей: имя и фраза «нечего делать» (как у settings
		// в одном ответе с defs) — клиент показывает их из БД.
		npcs, err := store.NPCs()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось получить NPC: " + err.Error()})
			return
		}
		npcMap := map[string]map[string]any{}
		for _, n := range npcs {
			npcMap[n.ID] = map[string]any{
				"name": n.Name, "greeting": n.Greeting,
				"model_path": n.ModelPath, "head_model": n.HeadModel,
				"weapon_model": n.WeaponModel, "weapon_look": n.WeaponLook,
				"faction": n.Faction, "class_id": n.ClassID,
				"armor_color": n.ArmorColor, "scale": n.Scale,
				"pos_x": n.PosX, "pos_y": n.PosY, "pos_z": n.PosZ,
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"quests": out, "npcs": npcMap})
	}
}

// apiSaveQuestState — сохранение состояния квестов персонажа в таблицу
// player_quests (журнал прогресса игрока, единственное место динамики).
// Санитизация структуры (как у талантов): считаем числа целей и длины строк,
// значения прогресса — 0..1000 (сервер не гейтит цели по определениям,
// чтобы не терять прогресс при правке квестов в БД).
func apiSaveQuestState(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token  string `json:"token"`
			Quests struct {
				Active map[string][]int `json:"active"`
				Done   []string         `json:"done"`
			} `json:"quests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "плохой JSON: " + err.Error()})
			return
		}
		_, charID, ok := sess.character(req.Token, store)
		if !ok || charID == 0 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "нет токена"})
			return
		}
		if len(req.Quests.Active) > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "слишком много активных квестов"})
			return
		}
		for qid, prog := range req.Quests.Active {
			if len(qid) > 100 || len(prog) > 16 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "некорректный квест в active"})
				return
			}
			for _, v := range prog {
				if v < 0 || v > 1000 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "прогресс вне диапазона"})
					return
				}
			}
		}
		if len(req.Quests.Done) > 1000 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "слишком много выполненных квестов"})
			return
		}
		for _, qid := range req.Quests.Done {
			if len(qid) > 100 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "слишком длинный ID квеста"})
				return
			}
		}
		// Нормализованная форма сохраняется в таблицу player_quests.
		state, err := json.Marshal(map[string]any{
			"active": req.Quests.Active,
			"done":   req.Quests.Done,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось сериализовать состояние: " + err.Error()})
			return
		}
		if err := store.SaveQuestState(charID, string(state)); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось сохранить квесты: " + err.Error()})
			return
		}
		log.Printf("quests saved: char #%d (active=%d done=%d)", charID, len(req.Quests.Active), len(req.Quests.Done))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// apiSaveNPCPositions — PUT /api/npcs/positions: ГМ сохраняет новые
// положения квестодателей в таблице npcs (инструмент передвижения NPC).
// Требуется токен ГМ (role >= 2) — обычный игрок не может двигать NPC.
func apiSaveNPCPositions(store Storage, sess *sessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token     string `json:"token"`
			Positions []struct {
				ID string  `json:"id"`
				X  float64 `json:"x"`
				Y  float64 `json:"y"`
				Z  float64 `json:"z"`
			} `json:"positions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "плохой JSON: " + err.Error()})
			return
		}
		_, role, ok := sess.accountRole(req.Token)
		if !ok || role < 2 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "нужны права ГМ"})
			return
		}
		if len(req.Positions) == 0 || len(req.Positions) > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "некорректное число позиций"})
			return
		}
		saved := 0
		for _, p := range req.Positions {
			if p.ID == "" || len(p.ID) > 100 ||
				math.Abs(p.X) > 100000 || math.Abs(p.Y) > 100000 || math.Abs(p.Z) > 100000 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "некорректная позиция NPC"})
				return
			}
			if err := store.UpdateNPCPosition(p.ID, p.X, p.Y, p.Z); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось сохранить " + p.ID + ": " + err.Error()})
				return
			}
			saved++
		}
		log.Printf("npc positions saved: %d by role %d", saved, role)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": saved})
	}
}
