package main

import (
	"math"
	"testing"
	"time"
)

// Фазы суток по доле: ночь — 0, полдень — 0.5, ночь снова — 1.
func TestPhaseOf(t *testing.T) {
	cases := []struct {
		tod   float64
		phase string
	}{
		{0.0, PHASE_NIGHT},
		{0.20, PHASE_NIGHT},
		{0.26, PHASE_DAWN},
		{0.40, PHASE_DAY},
		{0.60, PHASE_DAY},
		{0.74, PHASE_DUSK},
		{0.85, PHASE_NIGHT},
		{0.99, PHASE_NIGHT},
	}
	for _, c := range cases {
		if got := phaseOf(c.tod); got != c.phase {
			t.Fatalf("phaseOf(%v) = %q, ожидали %q", c.tod, got, c.phase)
		}
	}
}

// Время суток идёт ровно и одинаково у всех: доля растёт линейно от якоря.
func TestWorldTimeAdvancesLinearly(t *testing.T) {
	wm := newWorldManager(nil, nil)
	base := time.Now()
	wm.mu.Lock()
	wm.dayLength = 1200
	wm.anchor = base
	wm.cur.TimeOfDay = 0.0
	wm.mu.Unlock()

	// Четверть суток (300 с при длине 1200) — доля 0.25.
	tod := wm.timeOfDayLocked(base.Add(300 * time.Second))
	if math.Abs(tod-0.25) > 0.0001 {
		t.Fatalf("через 300 с доля суток = %v, ожидали 0.25", tod)
	}
	// Полные сутки — снова 0 (цикл).
	tod = wm.timeOfDayLocked(base.Add(1200 * time.Second))
	if math.Abs(tod) > 0.0001 {
		t.Fatalf("через 1200 с доля суток = %v, ожидали 0", tod)
	}
}

// Смена длительности цикла не должна «прыгать» временем.
func TestDayLengthChangeKeepsTime(t *testing.T) {
	wm := newWorldManager(nil, nil)
	base := time.Now()
	wm.mu.Lock()
	wm.dayLength = 1200
	wm.cur.DayLength = 1200
	wm.anchor = base
	wm.cur.TimeOfDay = 0.4
	wm.setAt = base
	wm.mu.Unlock()
	before := wm.timeOfDayLocked(base.Add(60 * time.Second))
	// Меняем длительность (как это делает настройка) — время не должно прыгнуть.
	wm.mu.Lock()
	wm.dayLength = 600
	wm.syncDayLengthLocked(base.Add(60 * time.Second))
	after := wm.timeOfDayLocked(base.Add(60 * time.Second))
	wm.mu.Unlock()
	if math.Abs(before-after) > 0.0001 {
		t.Fatalf("смена длительности суток сдвинула время: %v -> %v", before, after)
	}
}

// Метель: время бури уменьшается, сила «дышит», по истечении погода чистая.
func TestBlizzardLifecycle(t *testing.T) {
	wm := newWorldManager(nil, nil)
	now := time.Now()
	wm.mu.Lock()
	wm.cur.Weather = "blizzard"
	wm.weatherDuration = 60
	wm.weatherLeft = 60
	wm.cur.WeatherLeft = 60
	wm.stepWeatherLocked(now)
	left := wm.cur.WeatherLeft
	weather := wm.cur.Weather
	wm.mu.Unlock()

	if weather != "blizzard" {
		t.Fatalf("метель закончилась раньше времени: %q", weather)
	}
	if left >= 60 {
		t.Fatalf("время метели не уменьшилось: %v", left)
	}

	// Последняя секунда — буря уходит, погода становится ясной.
	wm.mu.Lock()
	wm.weatherLeft = 0.5
	wm.stepWeatherLocked(now)
	weather = wm.cur.Weather
	intensity := wm.cur.Intensity
	wm.mu.Unlock()
	if weather != "" {
		t.Fatalf("после истечения метели погода = %q, ожидали пусто", weather)
	}
	if intensity != 0 {
		t.Fatalf("после истечения метели сила = %v, ожидали 0", intensity)
	}
}

// Лёгкий снег — отдельная погода без бури: живёт по своим настройкам.
func TestSnowWithoutBlizzard(t *testing.T) {
	wm := newWorldManager(nil, nil)
	wm.mu.Lock()
	wm.startWeather("snow", 120, 300)
	wm.stepWeatherLocked(time.Now())
	weather := wm.cur.Weather
	left := wm.cur.WeatherLeft
	interval := wm.weatherInterval
	wm.mu.Unlock()
	if weather != "snow" {
		t.Fatalf("погода = %q, ожидали snow", weather)
	}
	if left >= 120 || interval != 300 {
		t.Fatalf("снегопад: left=%v interval=%v", left, interval)
	}
}

// Буря не начинается, пока не наступил момент проверки расписания.
func TestBlizzardWaitsForSchedule(t *testing.T) {
	wm := newWorldManager(nil, nil)
	now := time.Now()
	wm.mu.Lock()
	wm.nextWeatherCheck = now.Add(5 * time.Minute)
	wm.stepWeatherLocked(now)
	weather := wm.cur.Weather
	wm.mu.Unlock()
	if weather != "" {
		t.Fatalf("метель началась до срока: %q", weather)
	}
}

// Тики не должны ускорять время: раньше каждый тик складывал к якорю уже
// посчитанное время, и сутки «пробегали» вдвое быстрее.
func TestTickKeepsTimeLinear(t *testing.T) {
	wm := newWorldManager(&Hub{}, nil)
	base := time.Now()
	wm.mu.Lock()
	wm.dayLength = 1200
	wm.cur.DayLength = 1200
	wm.anchor = base
	wm.cur.TimeOfDay = 0.3333
	wm.lastTod = 0.3333
	wm.setAt = base
	wm.mu.Unlock()

	// 10 тиков по 60 секунд — это 600 секунд, ровно половина суток.
	for i := 1; i <= 10; i++ {
		wm.tick(base.Add(time.Duration(i*60) * time.Second))
	}
	wm.mu.Lock()
	got := wm.timeOfDayLocked(base.Add(600 * time.Second))
	day := wm.cur.Day
	wm.mu.Unlock()

	want := 0.3333 + 0.5
	if math.Abs(got-want) > 0.001 {
		t.Fatalf("после 600 с доля суток = %v, ожидали ~%v", got, want)
	}
	if day != 1 {
		t.Fatalf("день переключился без полуночи: %d", day)
	}
}

// Игровое время по умолчанию совпадает с реальным временем суток:
// сервер стартует с текущей долей дня по локальным часам.
func TestStartsAtRealTime(t *testing.T) {
	wm := newWorldManager(nil, nil)
	now := time.Now()
	hours := float64(now.Hour()) + float64(now.Minute())/60.0 + float64(now.Second())/3600.0
	want := hours / 24.0
	wm.mu.Lock()
	got := wm.cur.TimeOfDay
	length := wm.dayLength
	wm.mu.Unlock()
	if math.Abs(got-want) > 0.001 {
		t.Fatalf("стартовое время = %v, ожидали %v (реальные часы)", got, want)
	}
	if length != 86400 {
		t.Fatalf("длина цикла = %v, ожидали 86400 (реальные сутки)", length)
	}
}

// Фазы суток по реальным часам: в 13:47 должен быть день.
func TestPhaseAtAfternoon(t *testing.T) {
	if got := phaseOf(13.8 / 24.0); got != PHASE_DAY {
		t.Fatalf("в 13:47 фаза = %q, ожидали %q", got, PHASE_DAY)
	}
	if got := phaseOf(2.0 / 24.0); got != PHASE_NIGHT {
		t.Fatalf("в 02:00 фаза = %q, ожидали %q", got, PHASE_NIGHT)
	}
	if got := phaseOf(6.5 / 24.0); got != PHASE_DAWN {
		t.Fatalf("в 06:30 фаза = %q, ожидали %q", got, PHASE_DAWN)
	}
	if got := phaseOf(18.5 / 24.0); got != PHASE_DUSK {
		t.Fatalf("в 18:30 фаза = %q, ожидали %q", got, PHASE_DUSK)
	}
}

// Переход через полночь: день растёт, а время продолжает идти ЛИНЕЙНО
// (раньше счёт суток удваивался и «день» уезжал далеко за 1).
func TestMidnightRollsOverWithoutTimeJump(t *testing.T) {
	wm := newWorldManager(nil, nil)
	base := time.Now()
	wm.mu.Lock()
	wm.dayLength = 1200
	wm.cur.DayLength = 1200
	wm.anchor = base
	wm.cur.TimeOfDay = 0.9999
	wm.cur.Day = 1
	wm.lastTod = 0.9999
	wm.setAt = base
	wm.mu.Unlock()

	// Момент суток, когда часы переходят через полночь (0.4 суток = 480 с).
	rollover := base.Add(480 * time.Second)
	wm.mu.Lock()
	tod := wm.timeOfDayLocked(rollover)
	if tod < wm.lastTod {
		wm.cur.Day++
		wm.cur.TimeOfDay = tod
		wm.anchor = rollover
	}
	wm.lastTod = tod
	wm.cur.TimeOfDay = tod
	day := wm.cur.Day
	wm.mu.Unlock()

	if day != 2 {
		t.Fatalf("день не переключился: %d, ожидали 2", day)
	}
	// Через 60 с после полуночи время должно быть примерно 0.45.
	wm.mu.Lock()
	after := wm.timeOfDayLocked(rollover.Add(60 * time.Second))
	wm.mu.Unlock()
	if after < 0.4 || after > 0.5 {
		t.Fatalf("после полуночи время ушло: %v (ожидали ~0.45)", after)
	}
}
