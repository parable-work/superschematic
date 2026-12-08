package canonical

import (
	"errors"
	"strings"
	"testing"
)

// TestDateTimeMicros: a date-time with an offset reads as its microseconds
// since the Unix epoch, whatever its offset; digits past the microsecond
// are dropped, not rounded, before the epoch too; and what the dateTime
// rule refuses is an *Error of the class.
func TestDateTimeMicros(t *testing.T) {
	for _, c := range []struct {
		value  string
		micros int64
	}{
		{"1970-01-01T00:00:00Z", 0},
		{"2001-02-03T04:05:06Z", 981_173_106_000_000},
		{"2002-03-04T07:06:07.123456+02:00", 1_015_218_367_123_456},
		{"2002-03-04T05:06:07.123456Z", 1_015_218_367_123_456},
		{"2002-03-04 05:06:07.123456+00", 1_015_218_367_123_456},
		{"2005-06-07T08:09:10.1234569Z", 1_118_131_750_123_456},
		{"2005-06-07T08:09:10.123456999Z", 1_118_131_750_123_456},
		{"2005-06-07T08:09:10.1Z", 1_118_131_750_100_000},
		{"1969-12-31T23:59:59.999999Z", -1},
		{"1969-12-31T23:59:59.9999999Z", -1},
		{"1969-12-31T23:59:59.9999989Z", -2},
		{"1684-07-28T00:12:25.259009Z", -MaxExactMicros},
		{"2255-06-05T23:47:34.740991Z", MaxExactMicros},
		{"2255-06-05T23:47:34.740992Z", MaxExactMicros + 1},
		{"9999-12-31T23:59:59.999999Z", 253_402_300_799_999_999},
		{"0000-01-01T00:00:00Z", -62_167_219_200_000_000},
	} {
		got, err := DateTimeMicros(c.value)
		if err != nil || got != c.micros {
			t.Errorf("DateTimeMicros(%q) = %d, %v; want %d", c.value, got, err, c.micros)
		}
	}
	for _, c := range []struct{ value, refused string }{
		{"", "is not a date-time with an offset"},
		{"not a time", "is not a date-time with an offset"},
		{"2003-04-05T06:07:08", "is not a date-time with an offset"},
		{"2003-04-05", "is not a date-time with an offset"},
		{"2003-04-05 06:07", "is not a date-time with an offset"},
		{"2003-04-05T06:07:08.1234567890Z", "is not a date-time with an offset"},
		{"2003-02-30T06:07:08Z", "is not a valid date-time"},
		{"2003-04-05T24:00:00Z", "is not a valid date-time"},
		{"2003-04-05T06:07:60Z", "is not a valid date-time"},
		{"2003-04-05T06:07:08+24:00", "is a day or more"},
		{"9999-12-31T23:59:59-01:00", "falls outside the years 0000-9999"},
	} {
		_, err := DateTimeMicros(c.value)
		var refused *Error
		if !errors.As(err, &refused) || refused.Class != DateTime || !strings.Contains(refused.Message, c.refused) {
			t.Errorf("DateTimeMicros(%q) = %v, want it refused with %q", c.value, err, c.refused)
		}
	}
}

// TestMicrosDateTime: microseconds since the Unix epoch write as a
// canonical dateTime, which reads back as the same microseconds, and a time
// more than 2^53 - 1 of them from the epoch is refused.
func TestMicrosDateTime(t *testing.T) {
	for _, c := range []struct {
		micros int64
		text   string
	}{
		{0, "1970-01-01T00:00:00Z"},
		{981_173_106_000_000, "2001-02-03T04:05:06Z"},
		{1_015_218_367_123_456, "2002-03-04T05:06:07.123456Z"},
		{1_118_131_750_100_000, "2005-06-07T08:09:10.1Z"},
		{-1, "1969-12-31T23:59:59.999999Z"},
		{-MaxExactMicros, "1684-07-28T00:12:25.259009Z"},
		{MaxExactMicros, "2255-06-05T23:47:34.740991Z"},
	} {
		got, err := MicrosDateTime(c.micros)
		if err != nil || got != c.text {
			t.Errorf("MicrosDateTime(%d) = %q, %v; want %q", c.micros, got, err, c.text)
			continue
		}
		back, err := DateTimeMicros(got)
		if err != nil || back != c.micros {
			t.Errorf("DateTimeMicros(%q) = %d, %v; want %d", got, back, err, c.micros)
		}
		rule, err := Postgres(DateTime, []byte(`"`+got+`"`))
		if err != nil || string(rule) != `"`+got+`"` {
			t.Errorf("the dateTime rule reads %q as %s, %v; want it unchanged", got, rule, err)
		}
	}
	for _, micros := range []int64{MaxExactMicros + 1, -MaxExactMicros - 1} {
		if got, err := MicrosDateTime(micros); err == nil {
			t.Errorf("MicrosDateTime(%d) = %q, want it refused", micros, got)
		}
	}
}
