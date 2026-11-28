// Package schedule описывает окно времени, в которое сервису разрешено
// начинать прогоны генерации (нерабочее время, см. GEN_WINDOW).
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Window — набор правил вида «дни недели + интервал времени суток». Пустое
// окно (ни одного правила) означает «всегда открыто».
//
// Формат строки (см. Parse): правила через ";", в каждом — дни и интервал:
//
//	Mon-Fri 20:00-08:00; Sat-Sun *
//
// Дни — Mon..Sun, диапазоны через "-", перечисления через "," или "*" (все
// дни). Интервал — HH:MM-HH:MM или "*" (сутки целиком). Интервал, у которого
// конец не позже начала, переходит через полночь: "Fri 20:00-08:00" открыт с
// пятницы 20:00 до субботы 08:00 — день в правиле относится к началу
// интервала.
type Window struct {
	rules []rule
	loc   *time.Location
	raw   string
}

type rule struct {
	days  [7]bool       // индекс — time.Weekday
	start time.Duration // от полуночи
	dur   time.Duration // длина интервала, до 24h
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// Parse разбирает строку окна в часовом поясе loc (nil — UTC).
func Parse(spec string, loc *time.Location) (*Window, error) {
	if loc == nil {
		loc = time.UTC
	}
	w := &Window{loc: loc, raw: strings.TrimSpace(spec)}
	for _, part := range strings.Split(spec, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Fields(part)
		if len(fields) != 2 {
			return nil, fmt.Errorf("правило %q: ожидается «дни интервал», например «Mon-Fri 20:00-08:00»", part)
		}
		days, err := parseDays(fields[0])
		if err != nil {
			return nil, fmt.Errorf("правило %q: %w", part, err)
		}
		start, dur, err := parseInterval(fields[1])
		if err != nil {
			return nil, fmt.Errorf("правило %q: %w", part, err)
		}
		w.rules = append(w.rules, rule{days: days, start: start, dur: dur})
	}
	return w, nil
}

func parseDays(s string) ([7]bool, error) {
	var days [7]bool
	if s == "*" {
		for i := range days {
			days[i] = true
		}
		return days, nil
	}
	for _, item := range strings.Split(s, ",") {
		from, to, isRange := strings.Cut(item, "-")
		fd, ok := weekdays[strings.ToLower(strings.TrimSpace(from))]
		if !ok {
			return days, fmt.Errorf("неизвестный день %q", from)
		}
		if !isRange {
			days[fd] = true
			continue
		}
		td, ok := weekdays[strings.ToLower(strings.TrimSpace(to))]
		if !ok {
			return days, fmt.Errorf("неизвестный день %q", to)
		}
		for d := fd; ; d = (d + 1) % 7 {
			days[d] = true
			if d == td {
				break
			}
		}
	}
	return days, nil
}

func parseInterval(s string) (start, dur time.Duration, err error) {
	if s == "*" {
		return 0, 24 * time.Hour, nil
	}
	from, to, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("интервал %q: ожидается HH:MM-HH:MM или *", s)
	}
	if start, err = parseClock(from); err != nil {
		return 0, 0, err
	}
	end, err := parseClock(to)
	if err != nil {
		return 0, 0, err
	}
	dur = end - start
	if dur <= 0 {
		dur += 24 * time.Hour
	}
	return start, dur, nil
}

func parseClock(s string) (time.Duration, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, fmt.Errorf("время %q: ожидается HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 24 || mm < 0 || mm > 59 || (hh == 24 && mm != 0) {
		return 0, fmt.Errorf("время %q вне диапазона 00:00-24:00", s)
	}
	return time.Duration(hh)*time.Hour + time.Duration(mm)*time.Minute, nil
}

// Contains сообщает, открыто ли окно в момент t.
func (w *Window) Contains(t time.Time) bool {
	if w == nil || len(w.rules) == 0 {
		return true
	}
	t = t.In(w.loc)
	today := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, w.loc)
	// Интервал правила длится не больше суток, поэтому t может попасть
	// только в интервал, начавшийся сегодня или вчера.
	for _, day := range []time.Time{today, today.AddDate(0, 0, -1)} {
		for _, r := range w.rules {
			if !r.days[day.Weekday()] {
				continue
			}
			from := day.Add(r.start)
			if !t.Before(from) && t.Before(from.Add(r.dur)) {
				return true
			}
		}
	}
	return false
}

// String возвращает исходную строку окна (пусто — «всегда»).
func (w *Window) String() string {
	if w == nil || w.raw == "" {
		return "*"
	}
	return w.raw + " (" + w.loc.String() + ")"
}
