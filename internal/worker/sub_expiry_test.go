package worker

import (
	"testing"
	"time"
)

func TestCalendarDaysUntil(t *testing.T) {
	loc := time.FixedZone("WIB", 7*3600)
	// Cron sub-expiry-check berjalan 08:00 WIB.
	run := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 8, 0, 0, 0, loc) }

	cases := []struct {
		name    string
		now     time.Time
		expires time.Time
		want    int
	}{
		// NET.id: habis 1 Okt 2026 11:19 WIB.
		{"H-7 NET.id", run(2026, 9, 24), time.Date(2026, 10, 1, 11, 19, 0, 0, loc), 7},
		{"H-1 NET.id", run(2026, 9, 30), time.Date(2026, 10, 1, 11, 19, 0, 0, loc), 1},
		{"H0 NET.id", run(2026, 10, 1), time.Date(2026, 10, 1, 11, 19, 0, 0, loc), 0},
		// Habis dini hari WIB = hari sebelumnya di UTC; Truncate(24h) dulu
		// menghitungnya sehari lebih cepat.
		{"H-7 habis 03:00 WIB", run(2026, 9, 24), time.Date(2026, 10, 1, 3, 0, 0, 0, loc), 7},
		{"H0 habis 00:30 WIB", run(2026, 10, 1), time.Date(2026, 10, 1, 0, 30, 0, 0, loc), 0},
		{"sudah lewat sehari", run(2026, 10, 2), time.Date(2026, 10, 1, 23, 0, 0, 0, loc), -1},
		{"lintas bulan", run(2026, 8, 31), time.Date(2026, 9, 1, 6, 59, 0, 0, loc), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := calendarDaysUntil(tc.now, tc.expires.UTC(), loc); got != tc.want {
				t.Fatalf("calendarDaysUntil = %d, want %d", got, tc.want)
			}
		})
	}
}
