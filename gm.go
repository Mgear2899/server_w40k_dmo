// ГМ-команды (задача «роли»): роль аккаунта 2 = ГМ. Команды начинаются
// с точки («.») и НЕ попадают в общий чат. Создание/удаление NPC и мобов
// пишется в БД (таблица mob_spawns) и сразу применяется в мире через
// reloadDefs — без рестарта сервера.
//
//	.npc add <тип> [x] [z]  — поставить моба указанного типа (без координат
//	                          — на месте ГМ); печатает ID новой точки.
//	.npc del <id>            — убрать точку (враг исчезает у всех).
//	.npc list                — список точек спавна.
//	.help                    — эта справка.
package main

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// gmReply — системная строка ТОЛЬКО ГМу (не рассылается в общий чат).
func gmReply(c *Client, text string) {
	c.hub.sendTo(c.id, Message{
		Type: "chat", ID: "system", Nick: "[ГМ]",
		Text: text, TS: time.Now().UnixMilli(),
	})
}

// handleGMCommand — разбор и выполнение ГМ-команды. Вызывается из ветки
// chat (только для клиентов с ролью >= 2, см. main.go).
func (h *Hub) handleGMCommand(c *Client, text string) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return
	}
	switch strings.ToLower(fields[0]) {
	case ".npc":
		h.gmNpc(c, fields[1:])
	case ".help", ".команды", ".помощь":
		gmReply(c, "Команды ГМ: .npc add <тип> [x] [z] | .npc del <id> | .npc list")
	default:
		gmReply(c, "Неизвестная команда: "+fields[0]+" (см. .help)")
	}
}

// gmNpc — подкоманды работы с точками спавна (add/del/list).
func (h *Hub) gmNpc(c *Client, args []string) {
	if len(args) == 0 {
		gmReply(c, "Использование: .npc add <тип> [x] [z] | .npc del <id> | .npc list")
		return
	}
	switch strings.ToLower(args[0]) {
	case "add", "создать", "поставить":
		h.gmNpcAdd(c, args[1:])
	case "del", "delete", "remove", "удалить", "убрать":
		h.gmNpcDel(c, args[1:])
	case "list", "список":
		h.gmNpcList(c)
	default:
		gmReply(c, "Неизвестная подкоманда .npc: "+args[0]+" (add|del|list)")
	}
}

// gmNpcAdd — .npc add <тип> [x] [z]: добавить точку спавна в БД и заспавнить.
func (h *Hub) gmNpcAdd(c *Client, args []string) {
	if len(args) == 0 {
		gmReply(c, "Использование: .npc add <тип> [x] [z]  (тип — id из mobs)")
		return
	}
	mobType := args[0]
	// Тип должен существовать в таблице mobs (шаблон creature_template).
	if h.enemies == nil || !h.enemies.hasMobDef(mobType) {
		gmReply(c, "Неизвестный тип моба: "+mobType+" (нет в таблице mobs)")
		return
	}
	// Координаты: либо заданы явно, либо — позиция ГМ на карте.
	var x, z float64
	switch len(args) {
	case 1:
		st, ok := c.state()
		if !ok {
			gmReply(c, "Нет координат и нет позиции ГМ — укажи: .npc add <тип> <x> <z>")
			return
		}
		x, z = st.X, st.Z
	case 3:
		px, errX := strconv.ParseFloat(args[1], 64)
		pz, errZ := strconv.ParseFloat(args[2], 64)
		if errX != nil || errZ != nil {
			gmReply(c, "Координаты должны быть числами: .npc add <тип> <x> <z>")
			return
		}
		x, z = px, pz
	default:
		gmReply(c, "Использование: .npc add <тип> [x] [z]")
		return
	}
	// Уникальный ID точки: gm + nanotime (чтобы можно было .npc del <id>).
	spawnID := fmt.Sprintf("gm%d", time.Now().UnixNano())
	sp := &MobSpawn{ID: spawnID, MobID: mobType, X: x, Y: 0, Z: z, RespawnChance: 0}
	if err := h.store.CreateMobSpawn(sp); err != nil {
		gmReply(c, "Не удалось создать точку: "+err.Error())
		return
	}
	// Сразу подхватить в мир без ожидания 30-секундного reloadDefs.
	h.enemies.reloadDefs()
	log.Printf("ГМ %s: .npc add %s (%.1f, %.1f) -> id=%s", c.nick, mobType, x, z, spawnID)
	gmReply(c, fmt.Sprintf("Создан моб %s в (%.1f, %.1f). id=%s (удалить: .npc del %s)",
		mobType, x, z, spawnID, spawnID))
}

// gmNpcDel — .npc del <id>: убрать точку из БД; враг исчезает у всех.
func (h *Hub) gmNpcDel(c *Client, args []string) {
	if len(args) == 0 {
		gmReply(c, "Использование: .npc del <id>  (id см. .npc list)")
		return
	}
	id := args[0]
	if err := h.store.DeleteMobSpawn(id); err != nil {
		if err == ErrNotFound {
			gmReply(c, "Точка не найдена: "+id)
		} else {
			gmReply(c, "Не удалось удалить: "+err.Error())
		}
		return
	}
	h.enemies.reloadDefs()
	log.Printf("ГМ %s: .npc del %s", c.nick, id)
	gmReply(c, "Точка удалена: "+id)
}

// gmNpcList — .npc list: текущие точки спавна (из кэша EnemyManager).
func (h *Hub) gmNpcList(c *Client) {
	if h.enemies == nil {
		return
	}
	h.enemies.mu.RLock()
	spawns := make([]MobSpawn, len(h.enemies.spawns))
	copy(spawns, h.enemies.spawns)
	h.enemies.mu.RUnlock()
	gmReply(c, fmt.Sprintf("Точек спавна: %d", len(spawns)))
	for _, sp := range spawns {
		gmReply(c, fmt.Sprintf("  %s — %s (%.1f, %.1f)", sp.ID, sp.MobID, sp.X, sp.Z))
	}
}
