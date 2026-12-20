package consistency

import "testing"

func TestNormalizeValueAndEquality(t *testing.T) {
	t.Parallel()

	eqCases := []struct {
		name           string
		v1, u1, v2, u2 string
		wantUnit       string
		wantEqual      bool
	}{
		{"time_s_ms", "1", "s", "1000", "ms", "s", true},
		{"time_min_s", "2.5", "min", "150", "seconds", "s", true},
		{"time_hr_day", "24", "hrs", "1", "day", "s", true},
		{"time_us_unicode", "1_000", "µs", "1", "ms", "s", true},
		{"time_us_greek", "500", "μs", "500_000", "ns", "s", true},
		{"time_ns_distinct", "1", "ns", "2", "ns", "s", false},
		{"time_zero_vs_ns", "0", "ns", "1", "ns", "s", false},
		{"power_kw_w", "1", "kW", "1_000", "W", "W", true},
		{"power_mw_mw_case", "1", "MW", "1000", "kW", "W", true},
		{"power_milli_vs_mega", "1", "mW", "1", "MW", "W", false},
		{"bytes_kib", "1024", "B", "1", "KiB", "B", true},
		{"bytes_kb", "1000", "B", "1", "KB", "B", true},
		{"bytes_kb_vs_kib", "1000", "B", "1", "KiB", "B", false},
		{"bytes_mib_gib", "1024", "MiB", "1", "GiB", "B", true},
		{"voltage_mv_v", "500", "mV", "0.5", "V", "V", true},
		{"voltage_kv_v", "1.5", "kV", "1500", "V", "V", true},
		{"current_ma_a", "250", "mA", "0.25", "A", "A", true},
		{"freq_mhz_khz", "2.5", "MHz", "2500", "kHz", "Hz", true},
		{"freq_ghz_mhz", "1", "GHz", "1000", "MHz", "Hz", true},
		{"percent_aliases", "99.5", "%", "99.5", "percent", "%", true},
		{"percent_pct", "50", "pct", "50", "%", "%", true},
		{"unitless_underscores", "1_000", "", "1000.0", "", "", true},
		{"unitless_signed", "-42.5", "", "-42.5", "", "", true},
		{"unknown_same_unit", "10", "RPS", "10", "rps", "rps", true},
		{"unknown_diff_val", "10", "rpm", "20", "rpm", "rpm", false},
	}

	for _, tc := range eqCases {
		t.Run(tc.name, func(t *testing.T) {
			n1, b1, ok1 := NormalizeValue(tc.v1, tc.u1)
			n2, b2, ok2 := NormalizeValue(tc.v2, tc.u2)
			if !ok1 || !ok2 {
				t.Fatalf("NormalizeValue failed: (%q,%q)=%v, (%q,%q)=%v", tc.v1, tc.u1, ok1, tc.v2, tc.u2, ok2)
			}
			if b1 != tc.wantUnit || b2 != tc.wantUnit {
				t.Fatalf("base units = (%q,%q), want %q", b1, b2, tc.wantUnit)
			}
			if got := ValuesEqual(n1, n2); got != tc.wantEqual {
				t.Fatalf("ValuesEqual(%g, %g) = %v, want %v", n1, n2, got, tc.wantEqual)
			}
		})
	}

	t.Run("unknown_units_do_not_collide", func(t *testing.T) {
		_, b1, ok1 := NormalizeValue("10", "rpm")
		_, b2, ok2 := NormalizeValue("10", "bar")
		if !ok1 || !ok2 || b1 == b2 {
			t.Fatalf("expected distinct preserved units, got (%q,%v) vs (%q,%v)", b1, ok1, b2, ok2)
		}
	})

	t.Run("invalid_numbers_rejected", func(t *testing.T) {
		for _, raw := range []string{"", "abc", "NaN", "Inf", "-Inf", "1__0", "_10", "10_"} {
			if _, _, ok := NormalizeValue(raw, "s"); ok {
				t.Fatalf("expected %q to fail numeric parsing", raw)
			}
		}
	})
}
