package schedule

import (
	"testing"
	"time"
)

func TestWindowContains(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	w, err := Parse("Mon-Fri 20:00-08:00; Sat-Sun *", msk)
	if err != nil {
		t.Fatal(err)
	}

	// 2026-11-23 — понедельник.
	cases := []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 11, 23, 12, 0, 0, 0, msk), false}, // пн день
		{time.Date(2026, 11, 23, 19, 59, 0, 0, msk), false},
		{time.Date(2026, 11, 23, 20, 0, 0, 0, msk), true},      // пн вечер
		{time.Date(2026, 11, 24, 7, 59, 0, 0, msk), true},      // вт утро, интервал пн
		{time.Date(2026, 11, 24, 8, 0, 0, 0, msk), false},      // вт 08:00 — уже закрыто
		{time.Date(2026, 11, 23, 3, 0, 0, 0, msk), false},      // пн ночь: «Sun *» кончается в полночь
		{time.Date(2026, 11, 28, 13, 0, 0, 0, msk), true},      // сб день
		{time.Date(2026, 11, 28, 7, 0, 0, 0, msk), true},       // сб утро — и «Fri 20:00-08:00», и «Sat *»
		{time.Date(2026, 11, 30, 9, 0, 0, 0, msk), false},      // пн день
		{time.Date(2026, 11, 23, 17, 0, 0, 0, time.UTC), true}, // 20:00 MSK
	}
	for _, c := range cases {
		if got := w.Contains(c.at); got != c.want {
			t.Errorf("Contains(%s) = %v, want %v", c.at, got, c.want)
		}
	}
}

// Рекомендуемая запись (см. .env.example): ночи будней без перехода через
// полночь, выходные целиком — ночь с воскресенья на понедельник покрыта.
func TestWindowRecommendedSpec(t *testing.T) {
	w, err := Parse("Mon-Fri 00:00-08:00; Mon-Fri 20:00-24:00; Sat-Sun *", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	open := []time.Time{
		time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC),  // пн 03:00
		time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC), // пт 23:00
		time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), // вс день
	}
	closed := []time.Time{
		time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC),   // пн 08:00
		time.Date(2026, 11, 27, 19, 59, 0, 0, time.UTC), // пт 19:59
	}
	for _, at := range open {
		if !w.Contains(at) {
			t.Errorf("%s must be open", at)
		}
	}
	for _, at := range closed {
		if w.Contains(at) {
			t.Errorf("%s must be closed", at)
		}
	}
}

func TestWindowEmptyAlwaysOpen(t *testing.T) {
	w, err := Parse("  ", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !w.Contains(time.Now()) {
		t.Fatal("empty window must be always open")
	}
}

func TestWindowWrapAroundDays(t *testing.T) {
	w, err := Parse("Fri-Mon 10:00-11:00", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-29 — воскресенье, 2026-11-25 — среда.
	if !w.Contains(time.Date(2026, 11, 29, 10, 30, 0, 0, time.UTC)) {
		t.Error("sunday must be inside Fri-Mon")
	}
	if w.Contains(time.Date(2026, 11, 25, 10, 30, 0, 0, time.UTC)) {
		t.Error("wednesday must be outside Fri-Mon")
	}
}

func TestParseErrors(t *testing.T) {
	for _, spec := range []string{"Mon", "Xyz 10:00-11:00", "Mon 25:00-26:00", "Mon 10-11", "Mon 10:00"} {
		if _, err := Parse(spec, nil); err == nil {
			t.Errorf("Parse(%q) expected error", spec)
		}
	}
}
