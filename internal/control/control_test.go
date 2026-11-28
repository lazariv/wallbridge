package control

import "testing"

func TestDecide(t *testing.T) {
	box8 := DefaultSettings()                                // AXIbox as it is: minimum 8 A
	box6 := Settings{VoltageV: 230, BoxMinA: 6, BoxMaxA: 16} // if minChargeCurrent can be set to 6 A

	cases := []struct {
		name    string
		s       Settings
		in      Inputs
		wantA   float64
		wantGL  bool
		maxPowW float64 // 0 = don't check
	}{
		{"fast, no limit", box8, Inputs{Mode: ModeFast}, 16, false, 0},
		{"off", box8, Inputs{Mode: ModeOff, HasGridLimit: true, GridLimitW: 4200}, 0, false, 0},
		{"user max 10 A", box8, Inputs{Mode: ModeFast, UserMaxA: 10}, 10, false, 0},
		{"user max below box minimum -> pause", box8, Inputs{Mode: ModeFast, UserMaxA: 6}, 0, false, 0},

		// §14a 4.2 kW with the cars that exist
		{"14a, 1-phase car", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 1}, 16, false, 4200},
		{"14a, 2-phase car (this car): 9 A -> box step 8 A", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 2}, 8, true, 4200},
		{"14a, 3-phase car, box min 8 A -> pause", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 3}, 0, true, 4200},
		{"14a, 3-phase car, box min 6 A", box6, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 3}, 6, true, 4200},
		{"14a, phases unknown -> assume 3", box6, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200}, 6, true, 4200},
		{"14a, phases unknown, box min 8 -> pause", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200}, 0, true, 4200},

		// a higher limit from the Steuerbox (it may send more than 4.2 kW)
		{"14a 6 kW, 3-phase car", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 6000, Phases: 3}, 8, true, 6000},
		{"14a 11 kW, 3-phase car = no restriction", box8, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 11040, Phases: 3}, 16, false, 11040},
		{"14a and lower user max", box8, Inputs{Mode: ModeFast, UserMaxA: 8, HasGridLimit: true, GridLimitW: 4200, Phases: 2}, 8, false, 4200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(c.s, c.in)
			if got.CurrentA != c.wantA || got.GridLimited != c.wantGL {
				t.Fatalf("got %g A (grid limited %v, %q), want %g A (grid limited %v)",
					got.CurrentA, got.GridLimited, got.Reason, c.wantA, c.wantGL)
			}
			if c.maxPowW > 0 {
				phases := c.in.Phases
				if phases == 0 {
					phases = 3
				}
				if p := PowerW(got.CurrentA, c.s.VoltageV, phases); p > c.maxPowW {
					t.Fatalf("%g A on %d phases = %.0f W > limit %.0f W", got.CurrentA, phases, p, c.maxPowW)
				}
			}
		})
	}
}

// Whatever the car really does, the assumed phase count must never be lower than the real one
// while the limit is active: check every combination.
func TestNeverAboveLimit(t *testing.T) {
	for _, s := range []Settings{DefaultSettings(), {VoltageV: 230, BoxMinA: 6, BoxMaxA: 16}} {
		for _, limit := range []float64{4200, 5000, 6000, 7400, 9000, 11000} {
			for real := 1; real <= 3; real++ {
				for _, measured := range []int{0, real} { // unknown at first, then measured
					got := Decide(s, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: limit, Phases: measured})
					if p := PowerW(got.CurrentA, s.VoltageV, real); p > limit {
						t.Errorf("min %g A, limit %.0f W, real %d, measured %d: %g A = %.0f W",
							s.BoxMinA, limit, real, measured, got.CurrentA, p)
					}
				}
			}
		}
	}
}

func TestCountPhases(t *testing.T) {
	if n := CountPhases([]float64{15.2, 14.9, 0.1}, 1); n != 2 {
		t.Fatalf("got %d", n)
	}
	if n := CountPhases([]float64{0.1, 0.1, 0.1}, 1); n != 0 {
		t.Fatalf("got %d", n)
	}
}

// The AXIbox sets only fixed steps (box test 2026-11-22): the decision rounds down to them.
func TestSteps(t *testing.T) {
	s := DefaultSettings()
	cases := []struct {
		name string
		in   Inputs
		want float64
	}{
		{"4.2 kW on 2 phases: 9 A -> 8", Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 2}, 8},
		{"7 kW on 2 phases: 15 A -> 13", Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 7000, Phases: 2}, 13},
		{"user 12 A -> 10", Inputs{Mode: ModeFast, UserMaxA: 12}, 10},
		{"user 16 A", Inputs{Mode: ModeFast, UserMaxA: 16}, 16},
		{"4.2 kW on 3 phases: 6 A -> pause", Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 3}, 0},
	}
	for _, tc := range cases {
		if got := Decide(s, tc.in).CurrentA; got != tc.want {
			t.Errorf("%s: %g A, want %g", tc.name, got, tc.want)
		}
	}
	any := s
	any.Steps = nil
	if got := Decide(any, Inputs{Mode: ModeFast, HasGridLimit: true, GridLimitW: 4200, Phases: 2}).CurrentA; got != 9 {
		t.Errorf("without steps: %g A, want 9", got)
	}
}
