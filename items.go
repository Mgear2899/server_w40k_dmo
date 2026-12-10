// Справочник предметов: сервер отдаёт клиенту item_template (GET /api/items)
// в форме старого API (id/name/icon/type/rarity/...). Легаси-каталог
// больше не используется; базовый справочник встроен в бинарник (server/item_templates.json)
// и заливается в item_template при старте (идемпотентно по entry/slug).
package main

import (
	"log"
	"net/http"
)

// seedItems загружает справочник предметов в кэш. Таблицы БД сервер не
// трогает: item_template заполняется SQL-файлом server/item_template.sql.
// В dev-режиме без PostgreSQL используется встроенный снимок каталога.
func seedItems(store Storage) {
	if store == nil {
		return
	}
	seedItemTemplates(store)
	if err := reloadItemCatalog(store); err != nil {
		log.Printf("предметы: кэш справочника не загружен: %v", err)
		return
	}
	log.Printf("предметы: справочник загружен: %d шаблонов", itemCatalog.Len())
}

// apiGetItems — GET /api/items: все шаблоны предметов.
func apiGetItems(store Storage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := store.Items()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "не удалось загрузить предметы: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}
