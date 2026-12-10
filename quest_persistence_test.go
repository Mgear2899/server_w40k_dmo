package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuestSnapshotRoundTrip(t *testing.T) {
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatal(err)
	}
	sess := newSessions()
	// Регистрация + персонаж (как в реальном клиенте).
	rec := httptest.NewRecorder()
	apiRegister(store, sess)(rec, httptest.NewRequest(http.MethodPost, "/api/register",
		strings.NewReader(`{"login":"questpush","password":"secret"}`)))
	var reg map[string]any
	json.Unmarshal(rec.Body.Bytes(), &reg)
	token, _ := reg["token"].(string)
	rec = httptest.NewRecorder()
	apiCreateCharacter(store, sess)(rec, httptest.NewRequest(http.MethodPost, "/api/character",
		strings.NewReader(`{"token":"`+token+`","name":"QuestHero","faction":"sm","class_id":"tactical"}`)))

	// Снимок в НОВОМ формате клиента: active — массивы.
	body := `{"token":"` + token + `","quests":{"active":{"q_sm_patrol":[6,0]},"done":[]}}`
	rec = httptest.NewRecorder()
	apiSaveQuestState(store, sess)(rec, httptest.NewRequest(http.MethodPut, "/api/quests", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/quests: %d %s", rec.Code, rec.Body.String())
	}
	_, charID, _ := sess.character(token, store)
	got, err := store.GetQuestState(charID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "q_sm_patrol") || !strings.Contains(got, "6") {
		t.Fatalf("квест не сохранён: %s", got)
	}
	t.Logf("СОХРАНЕНО: %s", got)
}
