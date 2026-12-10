package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Запуск сервера НЕ из server/ (из корня проекта / двойной щелчок по .exe)
// раньше ломал навмеш: пути "../world/..." считались от cwd. Файлы должны
// находиться по уже существующему world/ без создания новых JSON.
func TestNavWorldFileFromProjectRoot(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd) }()
	root := filepath.Dir(cwd) // server/ -> корень проекта
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{navHeightmapJSON, navHeightmapF32, navPropsObstaclesJSON} {
		p := navWorldFile(rel)
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			t.Errorf("%s не найден при запуске из корня: %s (%v)", rel, p, err)
		}
	}
}

// Пустой props_obstacles.json (экспорт ещё не сделан) — не ошибка, а zero prop.
func TestEmptyPropsFileOK(t *testing.T) {
	p := filepath.Join(t.TempDir(), "props_obstacles.json")
	if err := os.WriteFile(p, []byte("  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rows, err := loadPropsObstacles(p)
	if err != nil || len(rows) != 0 {
		t.Fatalf("пустой файл пропов: rows=%v err=%v", rows, err)
	}
}
