// Препятствия мира (укрытия) для серверного навмеша: сид стандартной карты.
// Данные извлечены из Scene/Main.tscn (StaticBody3D в группе "cover") —
// позиция центра, поворот (yaw) и размер бокса. Сервер при старте заливает
// их в таблицу world_obstacles (идемпотентно по ID), затем строит сетку
// проходимости (navmesh.go): мобы обходят укрытия. Дальше правки — SQL-ом
// в таблице world_obstacles (перечитывается при reloadDefs).
package main

import "log"

// defaultObstacles — стандартные укрытия карты (см. header).
var defaultObstacles = []NavObstacle{
	{ID: "CrateMid1", X: 3, Z: 2, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateMid2", X: -6, Z: 2, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateNE1", X: 9, Z: -14, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateNE2", X: 10.5, Z: -13, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateSW1", X: -10, Z: 12, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateSW2", X: -10, Z: 13.6, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateStack1", X: -3, Z: -11, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateStack1Top", X: -3, Z: -11, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 1.4, MaxY: 2.8},
	{ID: "CrateStack2", X: 16, Z: 12, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 0, MaxY: 1.4},
	{ID: "CrateStack2Top", X: 16, Z: 12, Yaw: 0, SX: 1.4, SZ: 1.4, MinY: 1.4, MaxY: 2.8},
	{ID: "HighCoverE", X: 14, Z: 4, Yaw: 0, SX: 0.6, SZ: 6, MinY: 0, MaxY: 3},
	{ID: "HighCoverN", X: 0, Z: -16, Yaw: 0.25, SX: 8, SZ: 0.6, MinY: 0, MaxY: 3},
	{ID: "HighCoverNE", X: 12, Z: -10, Yaw: 0, SX: 4, SZ: 0.6, MinY: 0, MaxY: 3},
	{ID: "HighCoverNW", X: -12, Z: -10, Yaw: 0, SX: 4, SZ: 0.6, MinY: 0, MaxY: 3},
	{ID: "HighCoverNW2", X: -18, Z: -5.365857, Yaw: 1.5707963, SX: 4, SZ: 0.6, MinY: 0, MaxY: 3},
	{ID: "HighCoverW", X: -14, Z: 6, Yaw: 0, SX: 0.6, SZ: 6, MinY: 0, MaxY: 3},
	{ID: "HighCoverW2", X: -28, Z: 12, Yaw: 0, SX: 0.6, SZ: 6, MinY: 0.199, MaxY: 3.199},
	{ID: "HighCoverW3", X: -28, Z: 16.79308, Yaw: 0, SX: 0.6, SZ: 6, MinY: -1.128, MaxY: 1.872},
	{ID: "LowCoverE", X: 7, Z: -2, Yaw: 0, SX: 0.5, SZ: 5, MinY: 0, MaxY: 1.6},
	{ID: "LowCoverMid", X: 0, Z: -6, Yaw: 0, SX: 6, SZ: 0.5, MinY: 0, MaxY: 1.6},
	{ID: "LowCoverS", X: 0, Z: 16, Yaw: 0, SX: 7, SZ: 0.5, MinY: 0, MaxY: 1.6},
	{ID: "LowCoverSE", X: 5, Z: 10, Yaw: -0.4, SX: 5, SZ: 0.5, MinY: 0, MaxY: 1.6},
	{ID: "LowCoverSW", X: -4, Z: 8, Yaw: 0.5, SX: 5, SZ: 0.5, MinY: 0, MaxY: 1.6},
	{ID: "LowCoverW", X: -7, Z: -2, Yaw: 0, SX: 0.5, SZ: 5, MinY: 0, MaxY: 1.6},
}

// seedObstacles — влить стандартные укрытия в БД (идемпотентно по ID).
func seedObstacles(store Storage) {
	seeded := 0
	for i := range defaultObstacles {
		o := defaultObstacles[i]
		if err := store.CreateObstacle(&o); err != nil {
			if err == ErrExists {
				continue
			}
			log.Printf("препятствия: сид %s: %v", o.ID, err)
			continue
		}
		seeded++
	}
	if seeded > 0 {
		log.Printf("препятствия: добавлено укрытий в БД: %d", seeded)
	}
}
