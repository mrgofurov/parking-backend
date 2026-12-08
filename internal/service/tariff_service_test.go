package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
)

func TestCalculateFee_FreeMinutes(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{
		FreeMinutes:   15,
		HourlyPrice:   5000,
		DailyMaxPrice: 50000,
	}

	// 10 minutes (less than 15) -> 0 UZS
	res := svc.CalculateFee(tariff, nil, 10)
	if res.FinalFee != 0 {
		t.Errorf("Expected 0 UZS within free minutes, got %.0f", res.FinalFee)
	}

	// 15 minutes exact -> 0 UZS
	res = svc.CalculateFee(tariff, nil, 15)
	if res.FinalFee != 0 {
		t.Errorf("Expected 0 UZS for exact free minutes, got %.0f", res.FinalFee)
	}
}

func TestCalculateFee_HourlyPricing(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{
		FreeMinutes:   15,
		HourlyPrice:   5000,
		DailyMaxPrice: 60000,
	}

	// 30 minutes (15 min free + 15 min billable = 1 hour) -> 5,000 UZS
	res := svc.CalculateFee(tariff, nil, 30)
	if res.FinalFee != 5000 {
		t.Errorf("Expected 5000 UZS for 30 minutes, got %.0f", res.FinalFee)
	}

	// 90 minutes (15 min free + 75 min billable = 2 hours) -> 10,000 UZS
	res = svc.CalculateFee(tariff, nil, 90)
	if res.FinalFee != 10000 {
		t.Errorf("Expected 10000 UZS for 90 minutes, got %.0f", res.FinalFee)
	}
}

func TestCalculateFee_VIP100Discount(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{
		FreeMinutes:   15,
		HourlyPrice:   5000,
		DailyMaxPrice: 60000,
	}
	vipClient := &domain.Client{
		ID:           uuid.New(),
		FullName:     "VIP Rahbar",
		DiscountType: domain.DiscountFree100,
	}

	// 300 minutes (5 hours) -> should be 0 UZS
	res := svc.CalculateFee(tariff, vipClient, 300)
	if res.FinalFee != 0 {
		t.Errorf("Expected 0 UZS for 100%% VIP discount, got %.0f", res.FinalFee)
	}
}

func TestCalculateFee_Free1HDiscount(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{
		FreeMinutes:   15,
		HourlyPrice:   5000,
		DailyMaxPrice: 60000,
	}
	client1H := &domain.Client{
		ID:           uuid.New(),
		FullName:     "Jamshid",
		DiscountType: domain.DiscountFree1H, // 15 + 60 = 75 min free
	}

	// 70 minutes (under 75 min) -> 0 UZS
	res := svc.CalculateFee(tariff, client1H, 70)
	if res.FinalFee != 0 {
		t.Errorf("Expected 0 UZS within 75 min free period, got %.0f", res.FinalFee)
	}

	// 90 minutes (75 min free + 15 min billable = 1 hour) -> 5,000 UZS
	res = svc.CalculateFee(tariff, client1H, 90)
	if res.FinalFee != 5000 {
		t.Errorf("Expected 5000 UZS for 90 min with 1H discount, got %.0f", res.FinalFee)
	}
}

func TestCalculateFee_DailyMaxCap(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{
		FreeMinutes:   15,
		HourlyPrice:   5000,
		DailyMaxPrice: 30000, // 30,000 UZS cap
	}

	// 10 hours (600 min) -> normally 10 * 5000 = 50,000, capped at 30,000 UZS
	res := svc.CalculateFee(tariff, nil, 600)
	if res.FinalFee != 30000 {
		t.Errorf("Expected 30000 UZS daily cap, got %.0f", res.FinalFee)
	}
}

// However long the stay, the fee never exceeds the tariff's daily maximum: a
// car whose exit was missed and that leaves days later pays 60 000, not
// 60 000 per day.
func TestCalculateFee_MultiDayStayCappedAtDailyMax(t *testing.T) {
	svc := NewTariffService(nil)
	tariff := &domain.Tariff{FreeMinutes: 15, HourlyPrice: 10000, DailyMaxPrice: 60000}
	for _, min := range []int{1440, 1441, 26 * 60, 3 * 1440, 30 * 1440} {
		if res := svc.CalculateFee(tariff, nil, min); res.FinalFee != 60000 {
			t.Errorf("%d min: got %.0f, want 60000 (%s)", min, res.FinalFee, res.Description)
		}
	}
	// Below the cap the hourly price applies as before: 2 h 15 min → 2 h.
	if res := svc.CalculateFee(tariff, nil, 135); res.FinalFee != 20000 {
		t.Errorf("135 min: got %.0f, want 20000", res.FinalFee)
	}
	// A percentage discount applies to the capped fee.
	client := &domain.Client{DiscountType: domain.DiscountPercent, DiscountValue: 50}
	if res := svc.CalculateFee(tariff, client, 3*1440); res.FinalFee != 30000 {
		t.Errorf("3 days, 50%%: got %.0f, want 30000", res.FinalFee)
	}
	// No cap set: hourly for the whole stay.
	tariff.DailyMaxPrice = 0
	if res := svc.CalculateFee(tariff, nil, 1440); res.FinalFee != 240000 {
		t.Errorf("no cap, 24 h: got %.0f, want 240000", res.FinalFee)
	}
}
