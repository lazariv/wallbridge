// End-to-end tests: the real bridge controller against the simulated AXIbox over a real
// OCPP WebSocket, with shortened timings.
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazariv/wallbridge/internal/box"
	"github.com/lazariv/wallbridge/internal/boxsim"
	"github.com/lazariv/wallbridge/internal/control"
	"github.com/lazariv/wallbridge/internal/eventlog"
)

func TestMain(m *testing.M) {
	if os.Getenv("WB_VERBOSE") == "" {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	os.Exit(m.Run())
}

const station = "SN1234567890ABCD"

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func fastQuirks(resumeBy string) boxsim.Quirks {
	q := boxsim.RealBox()
	q.ResumeBy = resumeBy
	q.ApplyDelay = 80 * time.Millisecond
	q.Report = 100 * time.Millisecond
	return q
}

func setup(t *testing.T, q boxsim.Quirks, s control.Settings, opts ...func(*box.Config)) (*box.Controller, *boxsim.Sim) {
	t.Helper()
	port := freePort(t)
	c := newController(t, port, s, opts...)
	sim := boxsim.New(station, fmt.Sprintf("ws://127.0.0.1:%d", port), q)
	if err := sim.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Stop)
	eventually(t, 3*time.Second, "box connected", func() bool { return c.Snapshot().Connected })
	return c, sim
}

// eventDirs maps each controller to its event log directory (tests read the events).
var eventDirs sync.Map

// hasEvent reports whether the controller's event log has an event of this kind since t0.
func hasEvent(c *box.Controller, kind string, since time.Time) bool {
	d, ok := eventDirs.Load(c)
	if !ok {
		return false
	}
	files, _ := filepath.Glob(filepath.Join(d.(string), "events-*.jsonl"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, ln := range strings.Split(string(b), "\n") {
			var e struct {
				Event string    `json:"event"`
				Time  time.Time `json:"time"`
			}
			if json.Unmarshal([]byte(ln), &e) == nil && e.Event == kind && !e.Time.Before(since) {
				return true
			}
		}
	}
	return false
}

// never fails if ok becomes true within d.
func never(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			t.Fatalf("must not happen: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newController starts a bridge controller with test timings on a port.
func newController(t *testing.T, port int, s control.Settings, opts ...func(*box.Config)) *box.Controller {
	t.Helper()
	dir := t.TempDir()
	log, _ := eventlog.New(dir)
	cfg := box.Config{
		Port: port, StationID: station, AllowedTags: []string{"a1b2c3d4"}, Settings: s,
		Tick: 40 * time.Millisecond, VerifyAfter: 600 * time.Millisecond,
		StartRetry: 300 * time.Millisecond, RetryAfter: 300 * time.Millisecond,
		AvailabilityPause:  150 * time.Millisecond,
		SettleAfterConnect: 50 * time.Millisecond, ApplyGrace: 150 * time.Millisecond,
		TriggerReport: 50 * time.Millisecond, ReportTimeout: 3 * time.Second,
	}
	for _, o := range opts {
		o(&cfg)
	}
	c := box.New(cfg, log)
	eventDirs.Store(c, dir)
	go c.Run()
	// stop before the event directory is removed, and let late timers (TriggerMessage) finish
	t.Cleanup(func() { c.Stop(); time.Sleep(300 * time.Millisecond) })
	waitPort(t, port)
	return c
}

func waitPort(t *testing.T, port int) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("bridge did not listen")
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func car(phases int) boxsim.Car { return boxsim.Car{Phases: phases, MaxA: 16, ClimateA: 3} }

func charging(sim *boxsim.Sim, pilot float64) func() bool {
	return func() bool { s := sim.State(); return s.TxID != 0 && s.PilotA == pilot && s.DrawA > 0 }
}

// Plug in -> the bridge starts the session -> 16 A.
func TestPlugAndCharge(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging at 16 A", charging(sim, 16))
	eventually(t, 3*time.Second, "verified, 2 phases", func() bool { s := c.Snapshot(); return s.Verified && s.Phases == 2 })
}

// §14a 4.2 kW with the 2-phase car: 9 A = 4.14 kW, and back to 16 A afterwards.
func TestGridLimitTwoPhase(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging, 2 phases measured", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 2 })
	c.SetGridLimit(box.GridLimit{Active: true, W: 4200, Source: "test"})
	eventually(t, 3*time.Second, "8 A (9 A rounded down to the box step)", charging(sim, 8))
	if p := sim.State().PowerW; p > 4200 {
		t.Fatalf("power %.0f W above the limit", p)
	}
	c.SetGridLimit(box.GridLimit{})
	eventually(t, 3*time.Second, "back to 16 A", charging(sim, 16))
}

// §14a with a 3-phase car and the box minimum of 8 A: 6 A is not possible -> pause; after the
// limit the bridge must get the box charging again without unplugging.
func TestGridLimitThreePhasePauseAndResume(t *testing.T) {
	for _, resumeBy := range []string{"txprofile", "restart", "availability"} {
		t.Run(resumeBy, func(t *testing.T) {
			c, sim := setup(t, fastQuirks(resumeBy), control.DefaultSettings())
			sim.Plug(car(3))
			eventually(t, 3*time.Second, "charging, 3 phases", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 3 })
			c.SetGridLimit(box.GridLimit{Active: true, W: 4200, Source: "test"})
			eventually(t, 3*time.Second, "paused (pilot 0)", func() bool { s := sim.State(); return s.PilotA == 0 && s.DrawA == 0 })
			c.SetGridLimit(box.GridLimit{})
			eventually(t, 8*time.Second, "charging again at 16 A", charging(sim, 16))
			eventually(t, 3*time.Second, "resume method learned", func() bool { return c.Snapshot().ResumeMethod == resumeBy })
		})
	}
}

// Nothing resumes the box and it refuses a new start while plugged in: the bridge must say so
// (problem: unplug and plug in again), and a replug must work.
func TestResumeImpossible(t *testing.T) {
	q := fastQuirks("")
	q.RestartInFinishing = false
	c, sim := setup(t, q, control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 10*time.Second, "problem reported", func() bool { return c.Snapshot().Problem != "" })
	t.Logf("problem: %s", c.Snapshot().Problem)
	sim.Unplug()
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging after replug", charging(sim, 16))
}

// With the box minimum set to 6 A, the 3-phase car is held at 6 A = 4.14 kW instead of a pause.
func TestGridLimitThreePhaseMin6(t *testing.T) {
	s := control.DefaultSettings()
	s.BoxMinA = 6
	s.Steps = []float64{6, 8, 10, 13, 16}
	q := fastQuirks("restart")
	q.MinA = 6
	q.Steps = []float64{6, 8, 10, 13, 16}
	c, sim := setup(t, q, s)
	sim.Plug(car(3))
	eventually(t, 3*time.Second, "3 phases", func() bool { return c.Snapshot().Phases == 3 })
	c.SetGridLimit(box.GridLimit{Active: true, W: 4200, Source: "test"})
	eventually(t, 3*time.Second, "6 A", charging(sim, 6))
	if p := sim.State().PowerW; p > 4200 {
		t.Fatalf("power %.0f W above the limit", p)
	}
}

// A car plugged in while a limit is active: phases unknown -> assume 3 -> the safe side.
func TestPlugDuringLimit(t *testing.T) {
	s := control.DefaultSettings()
	s.BoxMinA = 6
	s.Steps = []float64{6, 8, 10, 13, 16}
	q := fastQuirks("restart")
	q.MinA = 6
	q.Steps = []float64{6, 8, 10, 13, 16}
	c, sim := setup(t, q, s)
	c.SetGridLimit(box.GridLimit{Active: true, W: 4200, Source: "test"})
	sim.Plug(car(3))
	eventually(t, 3*time.Second, "6 A from the start", charging(sim, 6))
	if p := sim.State().PowerW; p > 4200 {
		t.Fatalf("power %.0f W above the limit", p)
	}
}

// "Aus" and back: the box latches at 0 A; the bridge must resume without unplugging.
func TestOffAndResume(t *testing.T) {
	c, sim := setup(t, fastQuirks("txprofile"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { s := sim.State(); return s.PilotA == 0 && s.DrawA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 8*time.Second, "charging again", charging(sim, 16))
}

// Car full: the session stays, the pilot stays on, so climate control can draw power at any time.
func TestFullCarClimate(t *testing.T) {
	_, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	sim.SetFull(true)
	eventually(t, 3*time.Second, "full: SuspendedEV with pilot on", func() bool {
		s := sim.State()
		return s.Status == "SuspendedEV" && s.PilotA == 16 && s.DrawA == 0
	})
	time.Sleep(time.Second) // the bridge must not touch anything meanwhile
	sim.SetClimate(true)
	eventually(t, 2*time.Second, "climate draws power", func() bool { s := sim.State(); return s.DrawA == 3 && s.Status == "Charging" })
}

// A card tap ends the session; the bridge must not restart it until the user asks.
func TestCardStop(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	sim.TapCard("a1b2c3d4")
	eventually(t, 3*time.Second, "stopped by card", func() bool { return sim.State().TxID == 0 && c.Snapshot().UserStopped })
	time.Sleep(time.Second)
	if sim.State().TxID != 0 {
		t.Fatal("the bridge restarted a session the user stopped")
	}
	c.StartSession()
	eventually(t, 3*time.Second, "charging after start from HA", charging(sim, 16))
}

// An unknown card can neither start nor stop a session.
func TestUnknownCard(t *testing.T) {
	_, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	tx := sim.State().TxID
	sim.TapCard("deadbeef")
	time.Sleep(700 * time.Millisecond)
	if s := sim.State(); s.TxID != tx || s.DrawA == 0 {
		t.Fatal("an unknown card stopped the session")
	}
}

// Box reboot during a limit: the bridge re-sends the limit at once.
func TestRebootDuringLimit(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging, 2 phases", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 2 })
	c.SetGridLimit(box.GridLimit{Active: true, W: 4200, Source: "test"})
	eventually(t, 3*time.Second, "8 A (9 A rounded down to the box step)", charging(sim, 8))
	if err := sim.Reboot(); err != nil {
		t.Fatal(err)
	}
	// after the reboot the box would offer 16 A again unless the bridge re-applies the limit
	eventually(t, 3*time.Second, "reconnected", func() bool { return c.Snapshot().Connected })
	time.Sleep(500 * time.Millisecond)
	if s := sim.State(); s.PilotA > 9 {
		t.Fatalf("pilot %g A after reboot: limit not re-applied", s.PilotA)
	}
}

// Configuration from HA: read and change OCPP keys.
func TestBoxConfiguration(t *testing.T) {
	c, _ := setup(t, fastQuirks("restart"), control.DefaultSettings())
	keys, err := c.GetConfiguration(nil)
	if err != nil || len(keys) == 0 {
		t.Fatalf("keys %v err %v", keys, err)
	}
	st, err := c.ChangeConfiguration("MeterValueSampleInterval", "15")
	if err != nil || st != "Accepted" {
		t.Fatalf("%s %v", st, err)
	}
}

// After a resume by TxProfile, that profile outranks the TxDefaultProfile for the rest of the session
// (OCPP 1.6). Found in a test-script dry run against the simulator: later limits and pauses must still reach the box.
func TestLimitsAfterTxProfileResume(t *testing.T) {
	c, sim := setup(t, fastQuirks("txprofile"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 10*time.Second, "resumed", charging(sim, 16))
	eventually(t, 3*time.Second, "resumed by TxProfile", func() bool { return c.Snapshot().ResumeMethod == box.ResumeTxProfile })
	tx := c.Snapshot().TxID
	c.SetGridLimit(gridLimit(4200))
	eventually(t, 5*time.Second, "4.2 kW after the resume: 8 A", charging(sim, 8))
	c.SetMode(control.ModeOff)
	eventually(t, 5*time.Second, "off again", func() bool { return sim.State().PilotA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 10*time.Second, "resumed again at 8 A", charging(sim, 8))
	c.SetGridLimit(box.GridLimit{})
	eventually(t, 5*time.Second, "released: 16 A", charging(sim, 16))
	if got := c.Snapshot().TxID; got != tx {
		t.Fatalf("session changed: %d -> %d", tx, got)
	}
	// the next session: no TxProfile any more, limits go by the default profile again
	sim.Unplug()
	c.SetUserMax(10)
	sim.Plug(car(2))
	eventually(t, 5*time.Second, "next session at 10 A", charging(sim, 10))
	c.SetUserMax(0)
	eventually(t, 5*time.Second, "next session back to 16 A", charging(sim, 16))
	if p := c.Snapshot().Problem; p != "" {
		t.Fatalf("problem: %s", p)
	}
}

// The bridge restarts while the box keeps charging (crash, update, Pi reboot), with a TxProfile left on
// the box. Found in a test-script dry run against the simulator: the new bridge must take the running session over
// from the box's reports, and limits must work again.
func TestBridgeRestartAdoptsSession(t *testing.T) {
	c, sim := setup(t, fastQuirks("txprofile"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 10*time.Second, "resumed by TxProfile", func() bool {
		return charging(sim, 16)() && c.Snapshot().ResumeMethod == box.ResumeTxProfile
	})
	tx := sim.State().TxID

	c.Stop()
	c2 := newController(t, c.Port(), control.DefaultSettings())
	// cleanups run last-in first-out: stop the box before this second bridge, or a report in
	// flight to the stopped bridge holds the simulator's lock forever
	t.Cleanup(sim.Stop)
	eventually(t, 40*time.Second, "box reconnected", func() bool { return c2.Snapshot().Connected })
	eventually(t, 15*time.Second, "session adopted", func() bool { return c2.Snapshot().TxID == tx })
	eventually(t, 5*time.Second, "phases measured", func() bool { return c2.Snapshot().Phases == 2 })
	c2.SetGridLimit(gridLimit(4200))
	eventually(t, 5*time.Second, "4.2 kW after the restart: 8 A", charging(sim, 8))
	c2.SetGridLimit(box.GridLimit{})
	eventually(t, 5*time.Second, "released: 16 A", charging(sim, 16))
	if p := c2.Snapshot().Problem; p != "" {
		t.Fatalf("problem: %s", p)
	}
}

// learnRestart pauses and resumes once, so the bridge learns that this box resumes only with a
// new session (the real box, 2026-11-22).
func learnRestart(t *testing.T, c *box.Controller, sim *boxsim.Sim) {
	t.Helper()
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	c.SetMode(control.ModeFast)
	eventually(t, 10*time.Second, "resumed by restart", func() bool {
		return charging(sim, 16)() && c.Snapshot().ResumeMethod == box.ResumeRestart
	})
}

// Box test 2026-11-22: the box reports the pilot drop of a card stop before the StopTransaction.
// With "restart" learned, the bridge took the drop for "does not resume", restarted, and the
// restart hid the card stop: it started a session against the card.
func TestCardStopAfterLearnedRestart(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	learnRestart(t, c, sim)
	time.Sleep(300 * time.Millisecond) // let the new session's profile be verified
	sim.TapCard("a1b2c3d4")
	eventually(t, 3*time.Second, "session ended by the card", func() bool { return sim.State().TxID == 0 })
	never(t, 2*time.Second, "the bridge restarted the session against the card", func() bool { return sim.State().TxID != 0 })
	if !c.Snapshot().UserStopped {
		t.Fatal("the card stop is not marked as a user stop")
	}
	c.StartSession()
	eventually(t, 5*time.Second, "charging after a start from HA", charging(sim, 16))
}

// Once "restart" is learned, a resume after a pause restarts at once, without first sending the
// profile and waiting for the verification to fail (box test: 54-56 s instead of ~20 s).
func TestImmediateResumeAfterLearning(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	learnRestart(t, c, sim)
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off again", func() bool { return sim.State().PilotA == 0 })
	t0 := time.Now()
	c.SetMode(control.ModeFast)
	eventually(t, 5*time.Second, "resumed", charging(sim, 16))
	if hasEvent(c, "resume_try", t0) {
		t.Fatal("the resume went through the verification ladder instead of restarting at once")
	}
	if !hasEvent(c, "restart", t0) {
		t.Fatal("no immediate restart")
	}
	eventually(t, 3*time.Second, "the new session's profile verified", func() bool { return c.Snapshot().Verified })
}

// A limit between two of the box's steps: the bridge asks for the lower step and verifies it,
// instead of expecting 9 A, seeing 8 A and trying to "resume" (box test 2026-11-22).
func TestLimitBetweenStepsIsVerified(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging, 2 phases", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 2 })
	t0 := time.Now()
	c.SetGridLimit(gridLimit(4200))
	eventually(t, 3*time.Second, "8 A", charging(sim, 8))
	eventually(t, 3*time.Second, "verified", func() bool { return c.Snapshot().Verified })
	if got := c.Snapshot().Target.CurrentA; got != 8 {
		t.Fatalf("target %g A, want the box step 8 A", got)
	}
	never(t, time.Second, "a resume attempt", func() bool { return hasEvent(c, "resume_try", t0) })
	if p := sim.State().PowerW; p > 4200 {
		t.Fatalf("power %.0f W above the limit", p)
	}
}

// Without a step list the bridge learns the box's steps from its pilot reports: 9 A gives 8 A,
// so 9 is not a step; 12 A gives 10 A, so 11 and 12 are not. No resume attempts, no problem.
func TestLearnStepsWithoutList(t *testing.T) {
	s := control.DefaultSettings()
	s.Steps = nil
	c, sim := setup(t, fastQuirks("restart"), s) // the simulated box has the real steps 8/10/13/16
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	t0 := time.Now()
	c.SetUserMax(9)
	eventually(t, 5*time.Second, "learned: 9 A is the step 8 A", func() bool {
		snap := c.Snapshot()
		return charging(sim, 8)() && snap.Target.CurrentA == 8 && !slices.Contains(snap.Steps, 9)
	})
	c.SetUserMax(12)
	eventually(t, 5*time.Second, "learned: 12 A is the step 10 A", func() bool {
		snap := c.Snapshot()
		return charging(sim, 10)() && snap.Target.CurrentA == 10 &&
			!slices.Contains(snap.Steps, 11) && !slices.Contains(snap.Steps, 12)
	})
	c.SetUserMax(0)
	eventually(t, 5*time.Second, "back to 16 A", charging(sim, 16))
	if hasEvent(c, "resume_try", t0) {
		t.Fatal("a lower pilot started the resume sequence")
	}
	if p := c.Snapshot().Problem; p != "" {
		t.Fatalf("problem: %s", p)
	}
}

// A wrong step list (9 A, which the box does not have) is corrected by what the box does.
func TestWrongStepListCorrected(t *testing.T) {
	s := control.DefaultSettings()
	s.Steps = []float64{8, 9, 10, 13, 16}
	c, sim := setup(t, fastQuirks("restart"), s)
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging, 2 phases", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 2 })
	t0 := time.Now()
	c.SetGridLimit(gridLimit(4200))
	eventually(t, 5*time.Second, "8 A, with 9 dropped from the steps", func() bool {
		snap := c.Snapshot()
		return charging(sim, 8)() && snap.Target.CurrentA == 8 && snap.Verified && !slices.Contains(snap.Steps, 9)
	})
	if hasEvent(c, "resume_try", t0) {
		t.Fatal("the wrong step started the resume sequence")
	}
}

// With the resume method in the config, even the first pause resumes at once (no learning round).
func TestResumeMethodFromConfig(t *testing.T) {
	c, sim := setup(t, fastQuirks("restart"), control.DefaultSettings(),
		func(cfg *box.Config) { cfg.ResumeMethod = box.ResumeRestart })
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging", charging(sim, 16))
	c.SetMode(control.ModeOff)
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	t0 := time.Now()
	c.SetMode(control.ModeFast)
	eventually(t, 5*time.Second, "resumed", charging(sim, 16))
	if hasEvent(c, "resume_try", t0) || !hasEvent(c, "restart", t0) {
		t.Fatal("the first resume did not restart at once")
	}
}

func gridLimit(w float64) box.GridLimit { return box.GridLimit{Active: true, W: w, Source: "test"} }
