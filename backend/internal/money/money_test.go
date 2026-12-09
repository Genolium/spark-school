package money

import "testing"

func TestFromRublesAndBack(t *testing.T) {
	cases := []struct {
		rubles  float64
		kopecks Kopecks
	}{
		{6900, 690000},
		{6555.50, 655550},
		{0.1 + 0.2, 30},
		{3790.005, 379001},
	}
	for _, tc := range cases {
		if got := FromRubles(tc.rubles); got != tc.kopecks {
			t.Errorf("FromRubles(%v) = %d, want %d", tc.rubles, got, tc.kopecks)
		}
	}
	if FromRubles(14900).ToRubles() != 14900 {
		t.Fatal("round trip failed")
	}
}

func TestPercent(t *testing.T) {
	if got := Kopecks(690000).Percent(15); got != 103500 {
		t.Fatalf("15%% of 6900 = %d", got)
	}
	if got := Kopecks(399000).Percent(5); got != 19950 {
		t.Fatalf("5%% of 3990 = %d", got)
	}
}

func TestParse(t *testing.T) {
	for input, want := range map[string]Kopecks{
		"6900":    690000,
		"6900.50": 690050,
		"6900,50": 690050,
	} {
		got, err := Parse(input)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
}

func TestGrossUpNPDTax(t *testing.T) {
	cases := []struct {
		net  float64
		want float64
	}{
		{0, 0},
		{-100, 0},
		{1900, 1980},
		{3333, 3472},
		{5000, 5209},
		{6000, 6250},  // exact multiple of 96: 6250 * 0.96 == 6000.00
		{8591, 8949},  // 9990 - 14%
		{9990, 10407}, // 10407 * 0.96 == 9990.72
		{13751, 14324},
		{15990, 16657},
		{9490.50, 9886},
	}
	for _, tc := range cases {
		got := GrossUpNPDTaxRubles(tc.net)
		if got != tc.want {
			t.Errorf("GrossUpNPDTaxRubles(%v) = %v, want %v", tc.net, got, tc.want)
		}
		if tc.net > 0 {
			// Verify seller keeps at least net after 4% tax, and 1 RUB less would fall short.
			kept := int64(got) * 96
			need := int64(FromRubles(tc.net))
			if kept < need {
				t.Errorf("net=%v gross=%v: kept %d kopecks < need %d kopecks", tc.net, got, kept, need)
			}
			if (int64(got)-1)*96 >= need {
				t.Errorf("net=%v gross=%v: not minimal ceiling (gross-1 would still cover net)", tc.net, got)
			}
		}
	}
	if got := GrossUpNPDTaxInt(9990); got != 10407 {
		t.Fatalf("GrossUpNPDTaxInt(9990) = %d, want 10407", got)
	}
	if got := GrossUpNPDTaxInt(6000); got != 6250 {
		t.Fatalf("GrossUpNPDTaxInt(6000) = %d, want 6250", got)
	}
	if got := NPDTaxAmountRubles(9990); got != 417 {
		t.Fatalf("NPDTaxAmountRubles(9990) = %v, want 417", got)
	}
	if got := DiscountedRubles(9990, 14); got != 8591 {
		t.Fatalf("DiscountedRubles(9990, 14) = %v, want 8591", got)
	}
}
