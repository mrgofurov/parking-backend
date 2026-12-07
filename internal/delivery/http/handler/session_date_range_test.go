package handler

import (
	"testing"
	"time"
)

func TestParseEntryDateRange(t *testing.T) {
	loc := time.FixedZone("UZT", 5*3600)

	start, end, err := parseEntryDateRange("", "", loc)
	if err != nil || start != nil || end != nil {
		t.Fatalf("empty: got %v %v %v; want no bounds", start, end, err)
	}

	start, end, err = parseEntryDateRange("2026-12-07", "2026-12-07", loc)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 7, 0, 0, 0, 0, loc); !start.Equal(want) {
		t.Errorf("start = %v; want %v", start, want)
	}
	// A car that came in at 23:59:59 on the "to" day is inside, midnight is not.
	late := time.Date(2026, 12, 7, 23, 59, 59, 0, loc)
	midnight := time.Date(2026, 12, 8, 0, 0, 0, 0, loc)
	if end.Before(late) || !end.Before(midnight) {
		t.Errorf("end = %v; want the last moment of 2026-12-07", end)
	}

	for _, c := range [][2]string{{"07.12.2026", ""}, {"", "2026-13-01"}, {"2026-12-08", "2026-12-07"}} {
		if _, _, err := parseEntryDateRange(c[0], c[1], loc); err == nil {
			t.Errorf("parseEntryDateRange(%q, %q): want an error", c[0], c[1])
		}
	}
}
