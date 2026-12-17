package service

import (
	"testing"
	"time"

	"github.com/candrasyahputra/radius-server/internal/model"
)

func TestSubscriptionPeriod(t *testing.T) {
	now := time.Date(2026, 8, 30, 20, 18, 0, 0, time.UTC)
	future := time.Date(2026, 8, 31, 4, 19, 7, 0, time.UTC)
	past := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name          string
		currentExpiry *time.Time
		months        int
		wantStart     time.Time
		wantEnd       time.Time
	}{
		// NET.id 30 Agu 2026: bayar sehari sebelum habis → diperpanjang dari
		// tanggal habis, bukan dari hari bayar.
		{"perpanjang sebelum habis", &future, 1, future, time.Date(2026, 10, 1, 4, 19, 7, 0, time.UTC)},
		{"sudah habis mulai dari sekarang", &past, 1, now, now.AddDate(0, 1, 0)},
		{"belum pernah langganan", nil, 12, now, now.AddDate(1, 0, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end := subscriptionPeriod(now, tc.currentExpiry, tc.months)
			if !start.Equal(tc.wantStart) || !end.Equal(tc.wantEnd) {
				t.Fatalf("got %v – %v, want %v – %v", start, end, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

// Skenario Candio WIFI: langganan Growth tahunan habis 7 Mei 2027, tetapi masih
// ada order Starter 1 bulan pending sejak 31 Jul 2026. Order itu tidak boleh
// dipakai sebagai invoice perpanjangan.
func TestRenewalOrderReusable(t *testing.T) {
	const growth, starter, pro = "plan-growth", "plan-starter", "plan-pro"
	expires := time.Date(2027, 5, 7, 3, 28, 12, 0, time.UTC)

	order := func(planID string, months int, created time.Time) model.SubscriptionOrder {
		return model.SubscriptionOrder{PlanID: planID, DurationMonths: months, CreatedAt: created}
	}

	cases := []struct {
		name  string
		order model.SubscriptionOrder
		want  bool
	}{
		{"order Starter lama beda paket (Candio)", order(starter, 1, time.Date(2026, 7, 31, 2, 36, 0, 0, time.UTC)), false},
		{"order lama paket sama tapi bulanan untuk pelanggan tahunan", order(growth, 1, time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)), false},
		{"order lama paket & durasi sama", order(growth, 12, time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)), true},
		{"invoice otomatis H-7", order(growth, 12, time.Date(2027, 4, 30, 1, 0, 0, 0, time.UTC)), true},
		{"tenant pilih upgrade di jendela perpanjangan", order(pro, 1, time.Date(2027, 5, 2, 0, 0, 0, 0, time.UTC)), true},
		{"tepat di awal jendela H-8", order(starter, 1, expires.AddDate(0, 0, -renewalWindowDays)), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renewalOrderReusable(tc.order, growth, 12, &expires); got != tc.want {
				t.Fatalf("renewalOrderReusable = %v, want %v", got, tc.want)
			}
		})
	}

	if renewalOrderReusable(order(starter, 1, time.Now()), growth, 12, nil) {
		t.Fatal("tanpa plan_expires_at, order beda paket tidak boleh dipakai")
	}
}
