// Package control decides which current the wallbox may offer. It is pure logic: no I/O, no clock.
//
// §14a EnWG: while the grid operator's limit is active, the power drawn must stay at or below it.
// The power is current × voltage × the number of phases the car really uses, so the number of
// phases decides the current. It is measured per session; until it is known, 3 phases are
// assumed, which gives the lowest current and therefore stays on the safe side for any car.
package control

import (
	"fmt"
	"math"
)

// Mode is what the user asked for (Home Assistant, HTTP API).
type Mode string

const (
	ModeFast Mode = "fast" // charge with the allowed maximum
	ModeOff  Mode = "off"  // offer nothing
)

// Settings describe the box and the installation. They change rarely.
type Settings struct {
	VoltageV float64 // nominal phase voltage, 230
	BoxMinA  float64 // lowest current the box applies (AXIbox: 8 A, see minChargeCurrent)
	BoxMaxA  float64 // highest current of box and installation (16 A)

	// AssumePhases is used while the car's phases are not measured yet (0 = 3). 3 is always
	// safe. 2 lets this 2-phase car charge at once when plugged in during a §14a limit, but a
	// 3-phase car would then exceed the limit until its phases are measured (~10–20 s).
	AssumePhases int

	// Steps are the currents the box can actually set, ascending. The AXIbox has fixed steps: a
	// 9 A profile gives an 8 A pilot (box test 2026-11-22; seen 8, 10, 13, 16). A current between
	// two steps is rounded down to the lower one, so the pilot the box sets is the one expected.
	// Empty = any whole amp.
	Steps []float64
}

// AXIboxSteps are the pilot currents the AXIbox 11K was seen to set (2026-11-22).
var AXIboxSteps = []float64{8, 10, 13, 16}

// DefaultSettings match the AXIbox 11K as measured on 2026-11-10 and 2026-11-22.
func DefaultSettings() Settings {
	return Settings{VoltageV: 230, BoxMinA: 8, BoxMaxA: 16, AssumePhases: 3, Steps: AXIboxSteps}
}

// Inputs are the changing values the decision depends on.
type Inputs struct {
	Mode         Mode
	UserMaxA     float64 // 0 = no user limit
	HasGridLimit bool    // §14a limit (or failsafe limit) active
	GridLimitW   float64 // the limit in W, valid if HasGridLimit
	Phases       int     // phases the car used in this session (0 = not measured yet)
}

// Target is the decision.
type Target struct {
	CurrentA    float64 `json:"current_a"`    // what the charging profile says; 0 = pause
	PhasesUsed  int     `json:"phases_used"`  // phases the calculation assumed
	GridLimited bool    `json:"grid_limited"` // the §14a limit is what restricts the current
	Reason      string  `json:"reason"`
}

// AssumedPhases is used while the car's phases are unknown.
const AssumedPhases = 3

// Decide returns the current the box may offer.
func Decide(s Settings, in Inputs) Target {
	phases := in.Phases
	if phases <= 0 || phases > 3 {
		phases = s.AssumePhases
		if phases <= 0 || phases > 3 {
			phases = AssumedPhases
		}
	}
	t := Target{PhasesUsed: phases}

	if in.Mode == ModeOff {
		t.Reason = "mode off"
		return t
	}

	max := s.BoxMaxA
	reason := fmt.Sprintf("box maximum %g A", s.BoxMaxA)
	if in.UserMaxA > 0 && in.UserMaxA < max {
		max = in.UserMaxA
		reason = fmt.Sprintf("user maximum %g A", in.UserMaxA)
	}

	if in.HasGridLimit {
		gridA := GridAmps(in.GridLimitW, s.VoltageV, phases)
		if gridA < max {
			max = gridA
			t.GridLimited = true
			reason = fmt.Sprintf("§14a limit %.0f W on %d phase(s) -> %g A", in.GridLimitW, phases, gridA)
		}
	}

	if max < s.BoxMinA {
		// NR10: reducing to the next technically possible value, 0 kW included, is allowed.
		t.Reason = fmt.Sprintf("%s is below the box minimum %g A: pause", reason, s.BoxMinA)
		return t
	}
	if len(s.Steps) > 0 {
		step := StepAtOrBelow(s.Steps, max)
		if step < s.BoxMinA {
			t.Reason = fmt.Sprintf("%s: no box step at or below %g A: pause", reason, max)
			return t
		}
		if step < max {
			reason = fmt.Sprintf("%s, box step %g A", reason, step)
		}
		max = step
	}
	t.CurrentA = max
	t.Reason = reason
	return t
}

// StepAtOrBelow returns the highest step that is not above a (0 if there is none).
func StepAtOrBelow(steps []float64, a float64) float64 {
	best := 0.0
	for _, v := range steps {
		if v <= a && v > best {
			best = v
		}
	}
	return best
}

// GridAmps converts a power limit into whole amps per phase, rounded down so the power never
// exceeds the limit.
func GridAmps(limitW, voltageV float64, phases int) float64 {
	if limitW <= 0 || voltageV <= 0 || phases <= 0 {
		return 0
	}
	return math.Floor(limitW / (voltageV * float64(phases)))
}

// PowerW is the power the car draws at the given current on the given phases.
func PowerW(currentA, voltageV float64, phases int) float64 {
	return currentA * voltageV * float64(phases)
}

// CountPhases counts the phases that carry current (above threshold amps).
func CountPhases(currents []float64, threshold float64) int {
	n := 0
	for _, c := range currents {
		if c > threshold {
			n++
		}
	}
	return n
}
