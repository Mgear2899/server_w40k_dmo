package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Временный одноразовый парсер Main.tscn: извлекает укрытия (StaticBody3D в
// группе "cover") — позицию, поворот (yaw) и размер бокса — для сида
// таблицы world_obstacles. Запуск: go test -run TestExtractCovers -v.
func TestExtractCovers(t *testing.T) {
	data, err := os.ReadFile("../Scene/Main.tscn")
	if err != nil {
		t.Fatalf("чтение Main.tscn: %v", err)
	}
	lines := strings.Split(string(data), "\n")

	reShape := regexp.MustCompile(`^\[sub_resource type="BoxShape3D" id="([^"]+)"\]`)
	reSize := regexp.MustCompile(`^\s*size = Vector3\(([-0-9.eE]+), ([-0-9.eE]+), ([-0-9.eE]+)\)`)
	reCover := regexp.MustCompile(`^\[node name="([^"]+)" type="StaticBody3D"[^\]]*groups=\["cover"\]`)
	reXform := regexp.MustCompile(`^\s*transform = Transform3D\(([^)]+)\)`)
	reColChild := regexp.MustCompile(`^\[node name="CollisionShape3D".*parent="Map/([^"]+)"`)
	reShapeRef := regexp.MustCompile(`^\s*shape = SubResource\("([^"]+)"\)`)

	sizes := map[string][3]float64{}
	coverPos := map[string][3]float64{} // name -> [x, y, z]
	coverYaw := map[string]float64{}
	coverShape := map[string]string{}

	var curShape string
	var curCover string
	var curColChild string

	for _, ln := range lines {
		if m := reShape.FindStringSubmatch(ln); m != nil {
			curShape = m[1]
			continue
		}
		if curShape != "" {
			if m := reSize.FindStringSubmatch(ln); m != nil {
				a, _ := strconv.ParseFloat(m[1], 64)
				b, _ := strconv.ParseFloat(m[2], 64)
				c, _ := strconv.ParseFloat(m[3], 64)
				sizes[curShape] = [3]float64{a, b, c}
				curShape = ""
				continue
			}
		}
		if m := reCover.FindStringSubmatch(ln); m != nil {
			curCover = m[1]
			continue
		}
		if curCover != "" {
			if m := reXform.FindStringSubmatch(ln); m != nil {
				vals := strings.Split(m[1], ",")
				if len(vals) == 12 {
					f := make([]float64, 12)
					for i := 0; i < 12; i++ {
						f[i], _ = strconv.ParseFloat(strings.TrimSpace(vals[i]), 64)
					}
					// Basis row0 = (m0, m1, m2) = (cos, 0, sin) для Y-поворота.
					coverYaw[curCover] = atan2f(f[2], f[0])
					coverPos[curCover] = [3]float64{f[9], f[10], f[11]}
				}
				curCover = ""
				continue
			}
		}
		if m := reColChild.FindStringSubmatch(ln); m != nil {
			curColChild = m[1]
			continue
		}
		if curColChild != "" {
			if m := reShapeRef.FindStringSubmatch(ln); m != nil {
				coverShape[curColChild] = m[1]
				curColChild = ""
				continue
			}
		}
	}

	// Сборка в стабильном порядке (по имени).
	names := make([]string, 0, len(coverPos))
	for n := range coverPos {
		names = append(names, n)
	}
	// простая сортировка
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	fmt.Printf("// Извлечено укрытий: %d\n", len(names))
	fmt.Printf("var defaultObstacles = []NavObstacle{\n")
	for _, n := range names {
		pos := coverPos[n]
		yaw := coverYaw[n]
		sz := [3]float64{1, 1, 1}
		if sid, ok := coverShape[n]; ok {
			if v, ok2 := sizes[sid]; ok2 {
				sz = v
			}
		}
		fmt.Printf("\t{ID: %q, X: %g, Z: %g, Yaw: %g, SX: %g, SZ: %g, MinY: %g, MaxY: %g},\n",
			n, pos[0], pos[2], yaw, sz[0], sz[2], pos[1]-sz[1]/2, pos[1]+sz[1]/2)
	}
	fmt.Printf("}\n")
}
