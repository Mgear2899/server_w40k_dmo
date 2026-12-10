// Интеграционный тест REST-потока «несколько персонажей на аккаунт»:
// регистрация -> создание двух персонажей -> список -> выбор -> загрузка.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func doRequest(h http.HandlerFunc, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestCharacterListSelectREST(t *testing.T) {
	store, err := NewJSONStore(filepath.Join(t.TempDir(), "w40k.json"))
	if err != nil {
		t.Fatalf("хранилище: %v", err)
	}
	sess := newSessions()

	register := apiRegister(store, sess)
	code, body := doRequest(register, http.MethodPost, "/api/register",
		`{"login":"multi","password":"secret"}`)
	if code != 200 {
		t.Fatalf("register: %d %v", code, body)
	}
	token, _ := body["token"].(string)
	if token == "" {
		t.Fatal("нет токена")
	}

	create := apiCreateCharacter(store, sess)
	for _, name := range []string{"Воин", "Жрец"} {
		code, body = doRequest(create, http.MethodPost, "/api/character",
			`{"token":"`+token+`","name":"`+name+`","faction":"sm","class_id":"tactical","armor_color":"#3a4a6b"}`)
		if code != 200 {
			t.Fatalf("create %s: %d %v", name, code, body)
		}
	}

	list := apiListCharacters(store, sess)
	code, body = doRequest(list, http.MethodGet, "/api/characters?token="+token, "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, body)
	}
	chars, _ := body["characters"].([]any)
	if len(chars) != 2 {
		t.Fatalf("персонажей %d, хотели 2", len(chars))
	}
	selected, _ := body["selected_id"].(float64)
	if selected == 0 {
		t.Fatal("selected_id не задан")
	}
	secondID := int64(selected)

	// Выбираем первого персонажа и проверяем, что /api/character отдаёт его.
	first := chars[0].(map[string]any)
	firstID := int64(first["id"].(float64))
	selectH := apiSelectCharacter(store, sess)
	code, body = doRequest(selectH, http.MethodPost, "/api/characters",
		`{"token":"`+token+`","character_id":`+jsonNumber(firstID)+`}`)
	if code != 200 {
		t.Fatalf("select: %d %v", code, body)
	}

	get := apiGetCharacter(store, sess)
	code, body = doRequest(get, http.MethodGet, "/api/character?token="+token, "")
	if code != 200 || body["has_character"] != true {
		t.Fatalf("get: %d %v", code, body)
	}
	active := body["character"].(map[string]any)
	if int64(active["id"].(float64)) != firstID {
		t.Errorf("активный персонаж #%.0f, хотели #%d", active["id"], firstID)
	}
	if secondID == firstID {
		t.Error("новые персонажи получили одинаковый ID")
	}
}

func jsonNumber(v int64) string {
	return strconv.FormatInt(v, 10)
}
