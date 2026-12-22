package sqlite

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

var dateLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04Z07:00",
	"2006-01-02 15:04",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04",
	"2006-01-02",
	"15:04:05.999999999Z07:00",
	"15:04:05Z07:00",
	"15:04:05.999999999",
	"15:04:05",
}

func parseDateTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "now" {
		return time.Now().UTC(), true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return julianToTime(f), true
	}
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	// Time-only values use SQLite's 2000-01-01 default date.
	if t, err := time.Parse("15:04", s); err == nil {
		return time.Date(2000, 1, 1, t.Hour(), t.Minute(), 0, 0, time.UTC), true
	}
	return time.Time{}, false
}

func julianToTime(jd float64) time.Time {
	unix := (jd - 2440587.5) * 86400
	sec := int64(unix)
	nsec := int64((unix - float64(sec)) * 1e9)
	return time.Unix(sec, nsec).UTC()
}

func timeToJulian(t time.Time) float64 {
	return float64(t.UnixNano())/86400e9 + 2440587.5
}

func applyDateModifier(t time.Time, mod string) (time.Time, bool) {
	m := strings.TrimSpace(mod)
	switch {
	case strings.EqualFold(m, "start of day"):
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()), true
	case strings.EqualFold(m, "start of month"):
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location()), true
	case strings.EqualFold(m, "start of year"):
		return time.Date(t.Year(), 1, 1, 0, 0, 0, 0, t.Location()), true
	case strings.EqualFold(m, "localtime"):
		return t.In(time.Local), true
	case strings.EqualFold(m, "utc"):
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local).UTC(), true
	case strings.EqualFold(m, "subsec") || strings.EqualFold(m, "unixepoch") || strings.EqualFold(m, "julianday") || strings.EqualFold(m, "auto") || strings.EqualFold(m, "floor") || strings.EqualFold(m, "ceiling"):
		return t, true
	}
	if strings.HasPrefix(m, "+") || strings.HasPrefix(m, "-") {
		if nt, ok := parseDateShiftTime(t, m); ok {
			return nt, true
		}
	}
	if len(m) > 2 && (m[0] == '+' || m[0] == '-') {
		sign := 1.0
		if m[0] == '-' {
			sign = -1
		}
		parts := strings.Fields(m[1:])
		if len(parts) >= 2 {
			n, err := strconv.ParseFloat(parts[0], 64)
			if err == nil {
				n *= sign
				unit := strings.ToLower(parts[1])
				switch {
				case strings.HasPrefix(unit, "second"):
					return t.Add(time.Duration(n * float64(time.Second))), true
				case strings.HasPrefix(unit, "minute"):
					return t.Add(time.Duration(n * float64(time.Minute))), true
				case strings.HasPrefix(unit, "hour"):
					return t.Add(time.Duration(n * float64(time.Hour))), true
				case strings.HasPrefix(unit, "day"):
					return t.Add(time.Duration(n * 24 * float64(time.Hour))), true
				case strings.HasPrefix(unit, "month"):
					return t.AddDate(0, int(n), 0), true
				case strings.HasPrefix(unit, "year"):
					return t.AddDate(int(n), 0, 0), true
				}
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(m), "weekday ") {
		n, err := strconv.Atoi(strings.TrimSpace(m[8:]))
		if err == nil {
			step := 1
			if n < 0 {
				step = -1
				n = -n
			}
			want := n % 7
			for t.Weekday() != time.Weekday(want) {
				t = t.AddDate(0, 0, step)
			}
			return t, true
		}
	}
	return time.Time{}, false
}

func hasDateModifier(args []Value, name string) bool {
	for _, a := range args {
		if a.Kind != KindNull && strings.EqualFold(strings.TrimSpace(a.Text(EncUTF8)), name) {
			return true
		}
	}
	return false
}

func dateArgs(args []Value) (time.Time, bool, error) {
	t := time.Now().UTC()
	numeric := false
	unixMod := false
	if len(args) > 0 {
		if args[0].Kind == KindNull {
			return time.Time{}, false, nil
		}
		numeric = args[0].Kind == KindInt || args[0].Kind == KindFloat
		unixMod = len(args) > 1 && strings.EqualFold(strings.TrimSpace(args[1].Text(EncUTF8)), "unixepoch")
		auto := hasDateModifier(args[1:], "auto") && numeric
		if numeric {
			n := valueFloatOrZero(args[0])
			if auto && n >= 0 && n < 1e10 {
				t = time.Unix(int64(n), 0).UTC()
			} else if unixMod {
				t = time.Unix(int64(n), 0).UTC()
			} else {
				t = julianToTime(n)
			}
			if t.Year() < 0 || t.Year() > 9999 {
				return time.Time{}, false, nil
			}
		} else {
			s := args[0].Text(EncUTF8)
			var ok bool
			t, ok = parseDateTime(s)
			if !ok {
				return time.Time{}, false, nil
			}
		}
	}
	start := 1
	if numeric && unixMod {
		start = 2
	}
	if len(args) > 0 && strings.EqualFold(args[0].Text(EncUTF8), "unixepoch") {
		return time.Time{}, false, nil
	}
	// Apply unixepoch as a modifier on the first numeric argument.
	if len(args) > 1 && strings.EqualFold(args[1].Text(EncUTF8), "unixepoch") {
		if args[0].Kind == KindInt || args[0].Kind == KindFloat {
			t = time.Unix(int64(valueFloatOrZero(args[0])), 0).UTC()
			start = 2
		}
	}
	for i := start; i < len(args); i++ {
		if args[i].Kind == KindNull {
			return time.Time{}, false, nil
		}
		mod := args[i].Text(EncUTF8)
		if i+1 < len(args) && strings.EqualFold(strings.TrimSpace(args[i+1].Text(EncUTF8)), "floor") {
			if nt, ok := applyFloorShift(t, mod); ok {
				t = nt
				continue
			}
		}
		var ok bool
		t, ok = applyDateModifier(t, mod)
		if !ok {
			return time.Time{}, false, nil
		}
	}
	return t, true, nil
}

func valueFloatOrZero(v Value) float64 {
	if v.Kind == KindInt {
		return float64(v.Int)
	}
	if v.Kind == KindFloat {
		return v.Float
	}
	return 0
}

func dateTimeFunction(name string, args []Value) (Value, error) {
	if name == "timediff" {
		return timeDiffFunction(args)
	}
	if name == "current_date" || name == "current_time" || name == "current_timestamp" {
		args = nil
	}
	if name == "strftime" {
		if len(args) < 1 {
			return Value{}, fmt.Errorf("%w: strftime arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		subsec := hasDateModifier(args[1:], "subsec")
		t, ok, err := dateArgs(args[1:])
		if err != nil || !ok {
			return Null(), err
		}
		s, ok := strftimeFormat(args[0].Text(EncUTF8), t, subsec)
		if !ok {
			return Null(), nil
		}
		return Text(s), nil
	}
	subsec := hasDateModifier(args, "subsec")
	t, ok, err := dateArgs(args)
	if err != nil || !ok {
		return Null(), err
	}
	switch name {
	case "date", "current_date":
		return Text(t.Format("2006-01-02")), nil
	case "time", "current_time":
		if subsec {
			return Text(t.Format("15:04:05.000")), nil
		}
		return Text(t.Format("15:04:05")), nil
	case "datetime", "current_timestamp":
		if subsec {
			return Text(t.Format("2006-01-02 15:04:05.000")), nil
		}
		return Text(t.Format("2006-01-02 15:04:05")), nil
	case "julianday":
		return Float(timeToJulian(t)), nil
	case "unixepoch":
		if subsec {
			return Float(float64(t.UnixNano()) / 1e9), nil
		}
		return Int(t.Unix()), nil
	}
	return Null(), nil
}

func strftimeFormat(f string, t time.Time, subsec bool) (string, bool) {
	var b strings.Builder
	yday := t.YearDay() - 1
	for i := 0; i < len(f); i++ {
		if f[i] != '%' || i+1 >= len(f) {
			b.WriteByte(f[i])
			continue
		}
		i++
		switch f[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'e':
			fmt.Fprintf(&b, "%2d", t.Day())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case 'k':
			fmt.Fprintf(&b, "%2d", t.Hour())
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			fmt.Fprintf(&b, "%02d", h)
		case 'l':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			fmt.Fprintf(&b, "%2d", h)
		case 'p':
			if t.Hour() < 12 {
				b.WriteString("AM")
			} else {
				b.WriteString("PM")
			}
		case 'P':
			if t.Hour() < 12 {
				b.WriteString("am")
			} else {
				b.WriteString("pm")
			}
		case 'M':
			fmt.Fprintf(&b, "%02d", t.Minute())
		case 'S':
			fmt.Fprintf(&b, "%02d", t.Second())
		case 'f':
			fmt.Fprintf(&b, "%06.3f", float64(t.Second())+float64(t.Nanosecond())/1e9)
		case 's':
			if subsec {
				fmt.Fprintf(&b, "%d.%03d", t.Unix(), t.Nanosecond()/1e6)
			} else {
				b.WriteString(strconv.FormatInt(t.Unix(), 10))
			}
		case 'J':
			fmt.Fprintf(&b, "%.16g", timeToJulian(t))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'T':
			b.WriteString(t.Format("15:04:05"))
		case 'R':
			b.WriteString(t.Format("15:04"))
		case 'j':
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case 'w':
			b.WriteString(strconv.Itoa(int(t.Weekday())))
		case 'u':
			n := int(t.Weekday())
			if n == 0 {
				n = 7
			}
			b.WriteString(strconv.Itoa(n))
		case 'W':
			mon := (int(t.Weekday()) + 6) % 7
			fmt.Fprintf(&b, "%02d", (yday+7-mon)/7)
		case 'U':
			fmt.Fprintf(&b, "%02d", (yday+7-int(t.Weekday()))/7)
		case 'V':
			_, wk := t.ISOWeek()
			fmt.Fprintf(&b, "%02d", wk)
		case 'G':
			yr, _ := t.ISOWeek()
			fmt.Fprintf(&b, "%04d", yr)
		case 'g':
			yr, _ := t.ISOWeek()
			fmt.Fprintf(&b, "%02d", yr%100)
		case '%':
			b.WriteByte('%')
		default:
			return "", false
		}
	}
	return b.String(), true
}

func parseDateShiftTime(t time.Time, m string) (time.Time, bool) {
	sign := 1
	if m[0] == '-' {
		sign = -1
	}
	body := m[1:]
	if len(body) == 5 && body[2] == ':' {
		h, e1 := strconv.Atoi(body[:2])
		mi, e2 := strconv.Atoi(body[3:])
		if e1 == nil && e2 == nil {
			return t.Add(time.Duration(sign) * time.Duration(h*60+mi) * time.Minute), true
		}
	}
	if len(body) >= 10 && body[4] == '-' && body[7] == '-' {
		y, e1 := strconv.Atoi(body[:4])
		mo, e2 := strconv.Atoi(body[5:7])
		d, e3 := strconv.Atoi(body[8:10])
		if e1 == nil && e2 == nil && e3 == nil {
			v := t.AddDate(sign*y, sign*mo, sign*d)
			rest := body[10:]
			if len(rest) >= 6 && rest[0] == ' ' && rest[3] == ':' {
				h, _ := strconv.Atoi(rest[1:3])
				mi, _ := strconv.Atoi(rest[4:6])
				ss := 0
				if len(rest) >= 9 && rest[6] == ':' {
					ss, _ = strconv.Atoi(rest[7:9])
				}
				v = v.Add(time.Duration(sign) * time.Duration(h*3600+mi*60+ss) * time.Second)
			}
			return v, true
		}
	}
	return time.Time{}, false
}

func timeDiffFunction(args []Value) (Value, error) {
	if len(args) != 2 {
		return Value{}, fmt.Errorf("%w: timediff arity", ErrSyntax)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull {
		return Null(), nil
	}
	a, ok, err := dateArgs(args[:1])
	if err != nil || !ok {
		return Null(), err
	}
	b, ok, err := dateArgs(args[1:])
	if err != nil || !ok {
		return Null(), err
	}
	sign := "+"
	if a.Before(b) {
		a, b = b, a
		sign = "-"
	}
	years, months, days, ms := calendarDiff(b, a)
	hours := ms / 3600000
	ms -= hours * 3600000
	mins := ms / 60000
	ms -= mins * 60000
	secs := ms / 1000
	ms -= secs * 1000
	return Text(fmt.Sprintf("%s%04d-%02d-%02d %02d:%02d:%02d.%03d", sign, years, months, days, hours, mins, secs, ms)), nil
}

func calendarDiff(from, to time.Time) (years, months, days int, ms int64) {
	work := from
	for work.AddDate(1, 0, 0).Compare(to) <= 0 {
		work = work.AddDate(1, 0, 0)
		years++
	}
	for work.AddDate(0, 1, 0).Compare(to) <= 0 {
		work = work.AddDate(0, 1, 0)
		months++
	}
	for work.AddDate(0, 0, 1).Compare(to) <= 0 {
		work = work.AddDate(0, 0, 1)
		days++
	}
	ms = int64(to.Sub(work) / time.Millisecond)
	return
}

func applyFloorShift(t time.Time, mod string) (time.Time, bool) {
	m := strings.TrimSpace(mod)
	if len(m) < 3 || (m[0] != '+' && m[0] != '-') {
		return time.Time{}, false
	}
	sign := 1
	if m[0] == '-' {
		sign = -1
	}
	parts := strings.Fields(m[1:])
	if len(parts) < 2 {
		return time.Time{}, false
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil {
		return time.Time{}, false
	}
	unit := strings.ToLower(parts[1])
	if !strings.HasPrefix(unit, "month") && !strings.HasPrefix(unit, "year") {
		return time.Time{}, false
	}
	n *= sign
	year, month := t.Year(), t.Month()
	if strings.HasPrefix(unit, "month") {
		base := time.Date(year, month+time.Month(n), 1, 0, 0, 0, 0, t.Location())
		year, month = base.Year(), base.Month()
	} else {
		year += n
	}
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, t.Location()).Day()
	day := t.Day()
	if day > last {
		day = last
	}
	return time.Date(year, month, day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location()), true
}
