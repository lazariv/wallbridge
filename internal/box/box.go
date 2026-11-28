// Package box is the OCPP 1.6J central system for one EN+ AC011K (AXITEC AXIbox). It keeps the
// box at the current that package control decides, starts sessions, verifies every change by the
// pilot current the box itself reports, and tries to resume charging without unplugging.
package box

import (
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	ocpp16 "github.com/lorenzodonini/ocpp-go/ocpp1.6"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/remotetrigger"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/smartcharging"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/types"
	"github.com/lorenzodonini/ocpp-go/ws"

	"github.com/lazariv/wallbridge/internal/control"
	"github.com/lazariv/wallbridge/internal/enplus"
	"github.com/lazariv/wallbridge/internal/eventlog"
)

// Resume methods, tried in this order when the box keeps the pilot at 0 after a pause. The
// session-ending one (restart) comes last: if the box refuses a new start while the car stays
// plugged in, it would leave the car without a session.
const (
	ResumeResend       = "resend"       // send the profile again
	ResumeTxProfile    = "txprofile"    // TxProfile for the running transaction
	ResumeAvailability = "availability" // ChangeAvailability Inoperative -> Operative
	ResumeRestart      = "restart"      // RemoteStop, then RemoteStart
)

var defaultResumeOrder = []string{ResumeResend, ResumeTxProfile, ResumeAvailability, ResumeRestart}

type Config struct {
	Port        int
	StationID   string   // accept only this charge point id ("" = any)
	IdTag       string   // idTag used for RemoteStartTransaction
	AllowedTags []string // RFID cards allowed; empty = any card (not recommended)
	Settings    control.Settings
	Mode        control.Mode // start-up mode
	UserMaxA    float64
	ProfileID   int           // TxDefaultProfile id
	StackLevel  int           // 5 = highest on this box; replaces other programs' profile at the same level
	VerifyAfter time.Duration // how long the box has to report the new pilot (it reports every 10 s)
	StateFile   string        // remembers user settings and the resume method that worked
	PingWait    time.Duration // close the connection after this long without any message
	Tick        time.Duration // reconcile interval
	StartRetry  time.Duration // wait between RemoteStartTransaction attempts
	RetryAfter  time.Duration // wait after a refused or failed profile
	// AvailabilityPause is how long the box stays Inoperative in the availability resume method.
	AvailabilityPause time.Duration
	MaxRestarts       int // RemoteStart attempts while the car stays plugged in, then "replug"
	// SettleAfterConnect: after a (re)connect or boot the box first replays queued status
	// messages, some days old (box test 2026-11-22). No session is started until it has settled.
	SettleAfterConnect time.Duration
	// ApplyGrace: a pilot report counts as "the box did not follow" only if it came this long
	// after the profile was accepted (the box applies a profile within ~14 s).
	ApplyGrace time.Duration
	// TriggerReport: ask the box for fresh meter values this long after a profile was accepted,
	// instead of waiting for its routine report (sometimes only every 90 s). <0 = never.
	TriggerReport time.Duration
	// ReportTimeout: no pilot report for this long after a profile: show a problem.
	ReportTimeout time.Duration
	// ResumeMethod is the method known to resume this box after a pause, used until one is
	// learned (state.json). AXIbox: "restart" (box test 2026-11-22). "" = try them in order.
	ResumeMethod string
}

func (c *Config) defaults() {
	if c.Port == 0 {
		c.Port = 8887
	}
	if c.IdTag == "" {
		c.IdTag = "wallbridge"
	}
	if c.Settings.VoltageV == 0 {
		c.Settings = control.DefaultSettings()
	}
	if c.Mode == "" {
		c.Mode = control.ModeFast
	}
	if c.ProfileID == 0 {
		c.ProfileID = 1
	}
	if c.StackLevel == 0 {
		c.StackLevel = 5
	}
	if c.VerifyAfter == 0 {
		c.VerifyAfter = 25 * time.Second
	}
	if c.PingWait == 0 {
		c.PingWait = 3 * time.Minute
	}
	if c.Tick == 0 {
		c.Tick = 2 * time.Second
	}
	if c.StartRetry == 0 {
		c.StartRetry = 30 * time.Second
	}
	if c.RetryAfter == 0 {
		c.RetryAfter = 10 * time.Second
	}
	if c.AvailabilityPause == 0 {
		c.AvailabilityPause = 5 * time.Second
	}
	if c.MaxRestarts == 0 {
		c.MaxRestarts = 3
	}
	if c.SettleAfterConnect == 0 {
		c.SettleAfterConnect = 5 * time.Second
	}
	if c.ApplyGrace == 0 {
		c.ApplyGrace = 15 * time.Second
	}
	if c.TriggerReport == 0 {
		c.TriggerReport = 8 * time.Second
	}
	if c.ReportTimeout == 0 {
		c.ReportTimeout = 3 * time.Minute
	}
}

// GridLimit is the §14a limit (or failsafe limit) currently in force.
type GridLimit struct {
	Active bool    `json:"active"`
	W      float64 `json:"w"`
	Source string  `json:"source,omitempty"` // "eebus", "failsafe", "test"
}

// Snapshot is the state shown in Home Assistant and the HTTP API.
type Snapshot struct {
	Connected    bool           `json:"connected"`
	StationID    string         `json:"station_id"`
	Status       string         `json:"status"`
	TxID         int            `json:"transaction_id"`
	CarState     string         `json:"car_state"`
	PilotA       float64        `json:"pilot_a"`
	CurrentsA    [3]float64     `json:"currents_a"`
	VoltagesV    [3]float64     `json:"voltages_v"`
	PowerW       float64        `json:"power_w"`
	EnergyWh     float64        `json:"energy_wh"`
	Phases       int            `json:"phases"`
	RSSI         int            `json:"rssi"`
	TempC        float64        `json:"temp_c"`
	Mode         control.Mode   `json:"mode"`
	UserMaxA     float64        `json:"user_max_a"`
	Grid         GridLimit      `json:"grid_limit"`
	Target       control.Target `json:"target"`
	UserStopped  bool           `json:"user_stopped"`
	Verified     bool           `json:"verified"`
	Problem      string         `json:"problem,omitempty"`
	ResumeMethod string         `json:"resume_method,omitempty"`
	Steps        []float64      `json:"steps,omitempty"` // the box's current steps in use (configured + learned)
	SessionKWh   float64        `json:"session_kwh"`     // energy of the running session so far
	Sessions     []Session      `json:"sessions"`        // finished sessions, newest first
}

type persisted struct {
	Mode         control.Mode `json:"mode"`
	UserMaxA     float64      `json:"user_max_a"`
	ResumeMethod string       `json:"resume_method,omitempty"`
	StepsSeen    []int        `json:"steps_seen,omitempty"` // pilots the box was seen to set
	StepsNot     []int        `json:"steps_not,omitempty"`  // currents it rounded down: not its steps
	Sessions     []Session    `json:"sessions,omitempty"`
	OpenSession  *Session     `json:"open_session,omitempty"`
}

type state struct {
	cpID      string
	connected bool
	status    core.ChargePointStatus
	txID      int
	txSince   time.Time // start of the running session (box clock): older reports are history
	nextTxID  int

	params   enplus.ChargingParams
	paramsAt time.Time
	currents [3]float64
	voltages [3]float64
	powerW   float64
	energyWh float64
	phases   int
	rssi     int

	mode        control.Mode
	userMaxA    float64
	grid        GridLimit
	userStopped bool
	target      control.Target

	// profile bookkeeping
	needProfile bool
	txProfileTx int // the session that has our TxProfile installed (0 = none): it outranks the default
	// sessions that ended recently: a late report, or an id the box keeps putting into its MeterValues
	// after the session (2026-11-28), must not bring them back
	ended   []int
	sentA   float64 // last current sent, -1 = none
	pending bool
	retryAt time.Time

	// verification of the pilot the box reports
	verifying bool
	expectA   float64
	ackAt     time.Time
	deadline  time.Time
	verified  bool
	tooHigh   int
	problem   string

	// resuming without unplugging
	resumeIdx    int // index into resumeOrder() of the method in progress, -1 = not resuming
	restarting   bool
	resumeMethod string // the one that worked last time

	lastRemoteStart time.Time
	restartTries    int

	connectedAt  time.Time // the box's current connection; messages stamped earlier were queued offline
	settleUntil  time.Time // no session start before (the box replays queued status messages first)
	lastStatusTS time.Time // timestamp of the last StatusNotification applied (connector 1)
	triggerMeter int       // TriggerMessage(MeterValues): 0 = not tried, 1 = the box answers, -1 = it does not

	// the box's current steps, learned from its pilot reports
	stepsSeen   map[int]bool // pilots the box set
	stepsNot    map[int]bool // currents it rounded down: not one of its steps
	pilotAtSend float64      // the pilot when the last profile was sent
	lowerResent bool         // a lower, unchanged pilot already got one resend

	// charging session history (sessions.go)
	openSess *Session
	sessions []Session
}

type Controller struct {
	cfg  Config
	cs   ocpp16.CentralSystem
	log  *eventlog.Log
	mu   sync.Mutex
	st   state
	kick chan struct{}
	now  func() time.Time
	quit chan struct{}

	stopOnce sync.Once
}

func New(cfg Config, log *eventlog.Log) *Controller {
	cfg.defaults()
	c := &Controller{cfg: cfg, log: log, kick: make(chan struct{}, 1), now: time.Now, quit: make(chan struct{})}
	c.st.mode = cfg.Mode
	c.st.userMaxA = cfg.UserMaxA
	c.st.sentA = -1
	c.st.resumeIdx = -1
	c.st.nextTxID = int(time.Now().Unix() % 1_000_000_000)
	c.st.stepsSeen, c.st.stepsNot = map[int]bool{}, map[int]bool{}
	c.load()
	if c.st.resumeMethod == "" {
		c.st.resumeMethod = cfg.ResumeMethod
	}

	server := ws.NewServer()
	server.SetTimeoutConfig(ws.ServerTimeoutConfig{WriteWait: 10 * time.Second, PingWait: cfg.PingWait})
	c.cs = ocpp16.NewCentralSystem(nil, server)
	c.cs.SetNewChargingStationValidationHandler(func(id string, _ *http.Request) bool {
		ok := cfg.StationID == "" || id == cfg.StationID
		if !ok {
			c.log.Event("connect_refused", "station", id)
		}
		return ok
	})
	c.cs.SetCoreHandler(c)
	c.cs.SetFirmwareManagementHandler(fwHandler{})
	c.cs.SetNewChargePointHandler(c.onConnect)
	c.cs.SetChargePointDisconnectedHandler(c.onDisconnect)
	return c
}

// Run serves OCPP and reconciles until Stop. It blocks.
func (c *Controller) Run() {
	errs := c.cs.Errors() // create the channel before any connection (ocpp-go creates it lazily)
	go c.cs.Start(c.cfg.Port, "/{ws}")
	go func() {
		for err := range errs {
			slog.Debug("ocpp", "err", err)
		}
	}()
	t := time.NewTicker(c.cfg.Tick)
	defer t.Stop()
	for {
		select {
		case <-c.quit:
			c.cs.Stop()
			return
		case <-t.C:
		case <-c.kick:
		}
		c.reconcile()
	}
}

func (c *Controller) Stop() { c.stopOnce.Do(func() { close(c.quit) }) }

// Port is the OCPP port the controller listens on.
func (c *Controller) Port() int { return c.cfg.Port }

func (c *Controller) poke() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// ---------------------------------------------------------------- inputs

func (c *Controller) SetMode(m control.Mode) {
	c.mu.Lock()
	if m != c.st.mode {
		c.log.Event("mode", "mode", string(m))
		c.st.mode = m
		if m == control.ModeFast {
			c.st.userStopped = false
		}
	}
	c.mu.Unlock()
	c.save()
	c.poke()
}

func (c *Controller) SetUserMax(a float64) {
	c.mu.Lock()
	if a != c.st.userMaxA {
		c.log.Event("user_max", "a", a)
		c.st.userMaxA = a
	}
	c.mu.Unlock()
	c.save()
	c.poke()
}

// SetGridLimit is called by the EEBus side (or the test API) for every §14a change.
func (c *Controller) SetGridLimit(g GridLimit) {
	c.mu.Lock()
	if g != c.st.grid {
		c.log.Event("grid_limit", "active", g.Active, "w", g.W, "source", g.Source)
		c.st.grid = g
	}
	c.mu.Unlock()
	c.poke()
}

// StartSession clears a card stop and starts a session if the car is plugged in.
func (c *Controller) StartSession() {
	c.mu.Lock()
	c.st.userStopped = false
	c.st.lastRemoteStart = time.Time{}
	c.st.restartTries = 0
	c.mu.Unlock()
	c.log.Event("user_start")
	c.poke()
}

// StopSession ends the running session; no automatic restart until unplug or StartSession.
func (c *Controller) StopSession() {
	c.mu.Lock()
	c.st.userStopped = true
	cp, tx := c.st.cpID, c.st.txID
	c.mu.Unlock()
	c.log.Event("user_stop", "tx", tx)
	if cp != "" && tx != 0 {
		_ = c.cs.RemoteStopTransaction(cp, func(r *core.RemoteStopTransactionConfirmation, err error) {
			c.onRemoteStopAnswer(tx, r, err)
		}, tx)
	}
}

// onRemoteStopAnswer logs the box's answer to a RemoteStop. Rejected means the box has no such
// session (2026-11-28: it rejected stopping one the bridge still held): drop it, so the next plug-in
// or our own restart starts a fresh one. If the box does charge under another id, its pilot report
// brings that session back (adoption).
func (c *Controller) onRemoteStopAnswer(tx int, r *core.RemoteStopTransactionConfirmation, err error) {
	c.log.Event("remote_stop_answer", "status", statusOf(r, err), "tx", tx)
	if err != nil || r == nil || r.Status != types.RemoteStartStopStatusRejected {
		return
	}
	c.mu.Lock()
	dropped := c.st.txID == tx
	if dropped {
		c.dropSessionLocked("the box rejected stopping it", c.now(), "Other")
	}
	c.mu.Unlock()
	if dropped {
		c.save()
		c.poke()
	}
}

// dropSessionLocked forgets the running session without a StopTransaction for it: into the history as
// partial, with the box's register now as its end.
func (c *Controller) dropSessionLocked(why string, at time.Time, reason string) {
	s := &c.st
	tx := s.txID
	if tx == 0 {
		return
	}
	s.txID = 0
	s.markEnded(tx)
	if s.txProfileTx == tx {
		s.txProfileTx = 0
		s.needProfile = true
	}
	s.verifying = false
	if s.openSess != nil && s.openSess.Tx == tx {
		ses := *s.openSess
		s.openSess = nil
		finish(&ses, at, s.energyWh, reason, "")
		ses.Partial = true
		s.sessions = append([]Session{ses}, s.sessions...)
		if len(s.sessions) > MaxSessions {
			s.sessions = s.sessions[:MaxSessions]
		}
	}
	c.log.Event("session_dropped", "tx", tx, "why", why)
}

// markEnded remembers a session that ended (the last few).
func (s *state) markEnded(tx int) {
	if tx == 0 || s.wasEnded(tx) {
		return
	}
	s.ended = append(s.ended, tx)
	if len(s.ended) > 8 {
		s.ended = s.ended[len(s.ended)-8:]
	}
}

func (s *state) wasEnded(tx int) bool { return slices.Contains(s.ended, tx) }

func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.st
	return Snapshot{
		Connected: s.connected, StationID: s.cpID, Status: string(s.status), TxID: s.txID,
		CarState: s.params.CarState, PilotA: s.params.PilotA, CurrentsA: s.currents, VoltagesV: s.voltages,
		PowerW: s.powerW, EnergyWh: s.energyWh, Phases: s.phases, RSSI: s.rssi, TempC: s.params.AmbTempC,
		Mode: s.mode, UserMaxA: s.userMaxA, Grid: s.grid, Target: s.target, UserStopped: s.userStopped,
		Verified: s.verified, Problem: s.problem, ResumeMethod: s.resumeMethod,
		Steps:      c.settingsLocked().Steps,
		SessionKWh: c.sessionKWhLocked(), Sessions: c.sessionsLocked(),
	}
}

// ---------------------------------------------------------------- the loop

func (c *Controller) inputsLocked() control.Inputs {
	return control.Inputs{
		Mode: c.st.mode, UserMaxA: c.st.userMaxA,
		HasGridLimit: c.st.grid.Active, GridLimitW: c.st.grid.W, Phases: c.st.phases,
	}
}

// expectedPilot is what the box should tell the car for a profile current.
func (c *Controller) expectedPilot(a float64) float64 {
	if a <= 0 {
		return 0
	}
	return math.Max(a, c.cfg.Settings.BoxMinA)
}

func (c *Controller) reconcile() {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.st
	now := c.now()
	if !s.connected || s.cpID == "" {
		return
	}

	t := control.Decide(c.settingsLocked(), c.inputsLocked())
	if t.CurrentA != s.target.CurrentA || t.Reason != s.target.Reason {
		c.log.Event("target", "a", t.CurrentA, "phases", t.PhasesUsed, "grid_limited", t.GridLimited, "reason", t.Reason)
	}
	s.target = t

	// 1. the profile
	if !s.pending && now.After(s.retryAt) && (s.needProfile || t.CurrentA != s.sentA) {
		resumeNow := t.CurrentA > 0 && s.sentA == 0 && s.txID != 0 && !s.restarting &&
			s.resumeMethod == ResumeRestart && s.status != core.ChargePointStatusFinishing
		if t.CurrentA != s.sentA {
			s.resumeIdx = -1 // a new target starts a fresh resume attempt if needed
			s.lowerResent = false
		}
		if resumeNow {
			// this box resumes after a pause only with a new session (box test 2026-11-22): the
			// default profile carries the new current into it, then stop and start at once
			c.sendProfileLocked(t.CurrentA, "TxDefaultProfile", 0, false)
			s.resumeIdx = slices.Index(c.resumeOrder(), ResumeRestart)
			c.restartLocked("resume after pause")
		} else {
			c.sendProfileLocked(t.CurrentA, "TxDefaultProfile", 0, true)
		}
	}

	// 2. start a session when the car is plugged in (not while the box replays old status messages)
	want := s.mode != control.ModeOff && !s.userStopped
	if want && s.txID == 0 && now.Sub(s.lastRemoteStart) > c.cfg.StartRetry && !now.Before(s.settleUntil) {
		switch s.status {
		case core.ChargePointStatusPreparing:
			c.remoteStartLocked("car plugged in")
		case core.ChargePointStatusFinishing:
			// the box ended the session but the car is still plugged in (or our own restart)
			if s.restartTries < c.cfg.MaxRestarts {
				s.restartTries++
				c.remoteStartLocked("session ended, car still plugged in")
			} else if s.problem == "" || s.restarting {
				s.problem = "the box refuses a new session while the car is plugged in: unplug and plug in again"
				s.restarting = false
				s.resumeIdx = -1
				c.log.Event("restart_failed", "tries", s.restartTries)
			}
		}
	}

	// 3. verify the pilot the box reports
	c.verifyLocked(now)
}

// sendProfileLocked sends a charging profile. sticky: while our TxProfile is installed for the
// running session, a TxDefaultProfile is sent as TxProfile instead (it would be outranked).
func (c *Controller) sendProfileLocked(a float64, purpose string, txID int, sticky bool) {
	s := &c.st
	cp := s.cpID
	s.pending = true
	s.needProfile = false
	s.sentA = a
	s.verifying = false
	s.verified = false
	s.pilotAtSend = s.params.PilotA
	if sticky && purpose == "TxDefaultProfile" && s.txProfileTx != 0 && s.txProfileTx == s.txID {
		// a TxProfile outranks the TxDefaultProfile for this session (OCPP 1.6): replace it instead
		purpose, txID = "TxProfile", s.txID
	}
	pur := types.ChargingProfilePurposeTxDefaultProfile
	id := c.cfg.ProfileID
	if purpose == "TxProfile" {
		pur = types.ChargingProfilePurposeTxProfile
		id = c.cfg.ProfileID + 1
	}
	sched := types.NewChargingSchedule(types.ChargingRateUnitAmperes, types.NewChargingSchedulePeriod(0, a))
	prof := types.NewChargingProfile(id, c.cfg.StackLevel, pur, types.ChargingProfileKindAbsolute, sched)
	if txID != 0 {
		prof.TransactionId = txID
	}
	c.log.Event("profile_send", "a", a, "purpose", purpose, "tx", txID)
	err := c.cs.SetChargingProfile(cp, func(r *smartcharging.SetChargingProfileConfirmation, err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.st.pending = false
		st := statusOf(r, err)
		c.log.Event("profile_answer", "a", a, "purpose", purpose, "status", st)
		if st != "Accepted" {
			if purpose == "TxProfile" && c.st.txProfileTx == txID {
				c.st.txProfileTx = 0 // e.g. the session is gone: back to the default profile
			}
			c.st.needProfile = true
			c.st.retryAt = c.now().Add(c.cfg.RetryAfter)
			return
		}
		if purpose == "TxProfile" {
			c.st.txProfileTx = txID
		}
		c.st.ackAt = c.now()
		c.st.verifying = true
		c.st.expectA = c.expectedPilot(a)
		c.st.deadline = c.st.ackAt.Add(c.cfg.VerifyAfter)
		c.triggerReportLocked()
	}, 1, prof)
	if err != nil {
		s.pending = false
		s.needProfile = true
		s.retryAt = c.now().Add(c.cfg.RetryAfter)
		c.log.Event("profile_error", "err", err.Error())
	}
}

func (c *Controller) remoteStartLocked(why string) {
	s := &c.st
	s.lastRemoteStart = c.now()
	cp := s.cpID
	c.log.Event("remote_start", "why", why)
	_ = c.cs.RemoteStartTransaction(cp, func(r *core.RemoteStartTransactionConfirmation, err error) {
		c.log.Event("remote_start_answer", "status", statusOf(r, err))
	}, c.cfg.IdTag, func(req *core.RemoteStartTransactionRequest) { one := 1; req.ConnectorId = &one })
}

func (c *Controller) verifyLocked(now time.Time) {
	s := &c.st
	if !s.verifying || s.txID == 0 || s.params.CarState == "A" || s.restarting {
		return
	}
	fresh := s.paramsAt.After(s.ackAt)
	if fresh && math.Abs(s.params.PilotA-s.expectA) <= 0.6 {
		// one check per profile: a later change of the pilot (a card stop, the end of a session)
		// is not a failure to follow, so nothing must be "resumed" because of it
		s.verifying = false
		s.lowerResent = false
		if s.params.PilotA > 0.6 {
			c.learnStepsLocked(s.params.PilotA, s.params.PilotA)
		}
		if !s.verified {
			s.verified = true
			s.problem = ""
			s.tooHigh = 0
			c.log.Event("verified", "pilot_a", s.params.PilotA, "after_s", round1(now.Sub(s.ackAt).Seconds()))
			if s.resumeIdx >= 0 {
				m := c.resumeOrder()[s.resumeIdx]
				if m != s.resumeMethod {
					s.resumeMethod = m
					go c.save()
				}
				c.log.Event("resume_worked", "method", m)
				s.resumeIdx = -1
			}
		}
		return
	}
	if !now.After(s.deadline) {
		return
	}
	if !s.paramsAt.After(s.ackAt.Add(c.cfg.ApplyGrace)) {
		// no report yet from after the box had time to apply the profile: wait for one
		if now.After(s.ackAt.Add(c.cfg.ReportTimeout)) {
			s.problem = "the box sends no pilot report"
		}
		return
	}
	pilot := s.params.PilotA
	switch {
	case pilot > s.expectA+0.6:
		// the box offers more than allowed
		s.tooHigh++
		c.log.Event("pilot_too_high", "pilot_a", pilot, "expected_a", s.expectA, "count", s.tooHigh)
		if s.tooHigh == 1 {
			s.needProfile = true
			s.deadline = now.Add(c.cfg.VerifyAfter)
			return
		}
		s.problem = "the box does not follow the limit"
		if s.target.GridLimited && s.txID != 0 {
			// §14a has priority: end the session rather than draw too much
			c.log.Event("safety_stop", "pilot_a", pilot, "expected_a", s.expectA)
			s.userStopped = true
			cp, tx := s.cpID, s.txID
			_ = c.cs.RemoteStopTransaction(cp, func(r *core.RemoteStopTransactionConfirmation, err error) {
				c.onRemoteStopAnswer(tx, r, err)
			}, tx)
		}
		s.verifying = false
	case pilot < s.expectA-0.6 && pilot > 0.6:
		// lower, but not 0: the box rounded down to one of its steps (9 A -> 8 A), or it has not
		// taken the new value yet. Never a resume case: this box only "sticks" at 0.
		changed := math.Abs(pilot-s.pilotAtSend) > 0.6
		if !changed && !s.lowerResent {
			s.lowerResent = true
			c.log.Event("pilot_unchanged", "pilot_a", pilot, "expected_a", s.expectA)
			s.needProfile = true // send it once more, then accept whatever the box sets
			s.verifying = false
			return
		}
		if changed {
			c.learnStepsLocked(pilot, s.expectA)
		}
		c.log.Event("pilot_lower_accepted", "pilot_a", pilot, "expected_a", s.expectA, "learned", changed)
		s.verifying = false
		s.verified = true
		s.problem = ""
		s.lowerResent = false
		s.expectA = pilot
	case pilot < s.expectA-0.6:
		// the box offers nothing: it does not resume after a pause
		c.resumeStepLocked(now)
	}
}

// learnStepsLocked records what the box did with a requested current: it set pilot, so pilot is
// one of its steps, and every whole amp above it up to the request is not.
func (c *Controller) learnStepsLocked(pilot, requested float64) {
	s := &c.st
	p, r := int(math.Round(pilot)), int(math.Round(requested))
	changed := !s.stepsSeen[p] || s.stepsNot[p]
	s.stepsSeen[p] = true
	delete(s.stepsNot, p)
	var not []int
	for a := p + 1; a <= r; a++ {
		if !s.stepsSeen[a] && !s.stepsNot[a] {
			s.stepsNot[a] = true
			not = append(not, a)
			changed = true
		}
	}
	if changed {
		c.log.Event("steps_learned", "step", p, "not_steps", not, "requested", r)
		go c.save()
	}
}

// settingsLocked are the configured settings with the learned steps applied: the configured steps
// (or, without a list, every whole amp from the minimum to the maximum) plus the pilots the box
// was seen to set, minus the currents it rounded down.
func (c *Controller) settingsLocked() control.Settings {
	set := c.cfg.Settings
	if len(c.st.stepsSeen) == 0 && len(c.st.stepsNot) == 0 {
		return set
	}
	cand := map[int]bool{}
	if len(set.Steps) > 0 {
		for _, v := range set.Steps {
			cand[int(math.Round(v))] = true
		}
	} else {
		for a := int(math.Ceil(set.BoxMinA)); a <= int(math.Floor(set.BoxMaxA)); a++ {
			cand[a] = true
		}
	}
	for a := range c.st.stepsSeen {
		if float64(a) >= set.BoxMinA && float64(a) <= set.BoxMaxA {
			cand[a] = true
		}
	}
	for a := range c.st.stepsNot {
		delete(cand, a)
	}
	steps := make([]float64, 0, len(cand))
	for _, a := range sortedKeys(cand) {
		steps = append(steps, float64(a))
	}
	set.Steps = steps
	return set
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

func (c *Controller) resumeOrder() []string {
	order := slices.Clone(defaultResumeOrder)
	if m := c.st.resumeMethod; m != "" {
		if i := slices.Index(order, m); i > 0 {
			order = append([]string{m}, slices.Delete(order, i, i+1)...)
		}
	}
	return order
}

func (c *Controller) resumeStepLocked(now time.Time) {
	s := &c.st
	order := c.resumeOrder()
	s.resumeIdx++
	if s.resumeIdx >= len(order) {
		s.problem = "the box does not resume: unplug and plug in again"
		c.log.Event("resume_failed", "pilot_a", s.params.PilotA, "expected_a", s.expectA)
		s.verifying = false
		s.resumeIdx = -1
		return
	}
	m := order[s.resumeIdx]
	c.log.Event("resume_try", "method", m, "pilot_a", s.params.PilotA, "expected_a", s.expectA)
	cp, tx, a := s.cpID, s.txID, s.target.CurrentA
	wait := c.cfg.VerifyAfter
	switch m {
	case ResumeResend:
		c.sendProfileLocked(a, "TxDefaultProfile", 0, true)
	case ResumeTxProfile:
		c.sendProfileLocked(a, "TxProfile", tx, true)
	case ResumeRestart:
		c.restartLocked("resume")
		wait = 2 * c.cfg.VerifyAfter
	case ResumeAvailability:
		_ = c.cs.ChangeAvailability(cp, func(r *core.ChangeAvailabilityConfirmation, err error) {
			c.log.Event("availability_answer", "type", "Inoperative", "status", statusOf(r, err))
			time.AfterFunc(c.cfg.AvailabilityPause, func() {
				_ = c.cs.ChangeAvailability(cp, func(r *core.ChangeAvailabilityConfirmation, err error) {
					c.log.Event("availability_answer", "type", "Operative", "status", statusOf(r, err))
				}, 1, core.AvailabilityTypeOperative)
			})
		}, 1, core.AvailabilityTypeInoperative)
		wait = 2*c.cfg.VerifyAfter + c.cfg.AvailabilityPause
	}
	// keep verifying against the same expectation with a fresh deadline
	s.verifying = true
	s.ackAt = now
	s.deadline = now.Add(wait)
}

// restartLocked ends the running session (RemoteStop); the box goes to Finishing with the car
// still plugged in, and reconcile starts a new session there. This box resumes after a pause
// only this way.
func (c *Controller) restartLocked(why string) {
	s := &c.st
	s.restarting = true
	s.restartTries = 0
	s.lastRemoteStart = time.Time{}
	cp, tx := s.cpID, s.txID
	c.log.Event("restart", "why", why, "tx", tx)
	_ = c.cs.RemoteStopTransaction(cp, func(r *core.RemoteStopTransactionConfirmation, err error) {
		c.onRemoteStopAnswer(tx, r, err)
	}, tx)
}

// triggerReportLocked asks the box for fresh meter values (and with them its pilot report) a
// few seconds after a profile was accepted. Stops trying if the box does not support it.
func (c *Controller) triggerReportLocked() {
	if c.cfg.TriggerReport < 0 || c.st.triggerMeter < 0 {
		return
	}
	cp := c.st.cpID
	time.AfterFunc(c.cfg.TriggerReport, func() {
		one := 1
		_ = c.cs.TriggerMessage(cp, func(r *remotetrigger.TriggerMessageConfirmation, err error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			ok := err == nil && r != nil && r.Status == remotetrigger.TriggerMessageStatusAccepted
			was := c.st.triggerMeter
			if ok {
				c.st.triggerMeter = 1
			} else {
				c.st.triggerMeter = -1
			}
			if was == 0 {
				c.log.Event("trigger_meter_values", "status", statusOf(r, err))
			}
		}, core.MeterValuesFeatureName, func(req *remotetrigger.TriggerMessageRequest) { req.ConnectorId = &one })
	})
}

// ---------------------------------------------------------------- connection

func (c *Controller) onConnect(cp ocpp16.ChargePointConnection) {
	c.mu.Lock()
	c.st.cpID = cp.ID()
	c.st.connected = true
	c.st.needProfile = true
	c.st.pending = false
	c.st.retryAt = time.Time{}
	c.st.connectedAt = c.now()
	c.st.settleUntil = c.st.connectedAt.Add(c.cfg.SettleAfterConnect)
	c.mu.Unlock()
	c.log.Event("box_connected", "station", cp.ID(), "addr", cp.RemoteAddr().String())
	// ask for the current status; the box answers with a StatusNotification
	time.AfterFunc(2*time.Second, func() {
		_ = c.cs.TriggerMessage(cp.ID(), func(*remotetrigger.TriggerMessageConfirmation, error) {},
			remotetrigger.MessageTrigger(core.StatusNotificationFeatureName))
	})
	c.poke()
}

func (c *Controller) onDisconnect(cp ocpp16.ChargePointConnection) {
	c.mu.Lock()
	c.st.connected = false
	c.st.pending = false
	c.st.verifying = false
	c.mu.Unlock()
	c.log.Event("box_disconnected", "station", cp.ID())
}

// ---------------------------------------------------------------- OCPP handlers (box -> us)

func (c *Controller) OnBootNotification(id string, r *core.BootNotificationRequest) (*core.BootNotificationConfirmation, error) {
	c.log.Event("box_boot", "station", id, "vendor", r.ChargePointVendor, "model", r.ChargePointModel, "firmware", r.FirmwareVersion)
	c.mu.Lock()
	c.st.needProfile = true
	c.st.settleUntil = c.now().Add(c.cfg.SettleAfterConnect)
	c.st.lastStatusTS = time.Time{} // its clock may have jumped while it was down
	c.mu.Unlock()
	c.poke()
	return core.NewBootNotificationConfirmation(types.NewDateTime(c.now()), 60, core.RegistrationStatusAccepted), nil
}

func (c *Controller) OnHeartbeat(string, *core.HeartbeatRequest) (*core.HeartbeatConfirmation, error) {
	return core.NewHeartbeatConfirmation(types.NewDateTime(c.now())), nil
}

func (c *Controller) OnAuthorize(_ string, r *core.AuthorizeRequest) (*core.AuthorizeConfirmation, error) {
	ok := c.tagAllowed(r.IdTag)
	c.log.Event("card", "id_tag", r.IdTag, "accepted", ok)
	st := types.AuthorizationStatusAccepted
	if !ok {
		st = types.AuthorizationStatusInvalid
	}
	return core.NewAuthorizationConfirmation(types.NewIdTagInfo(st)), nil
}

func (c *Controller) tagAllowed(tag string) bool {
	if tag == c.cfg.IdTag || len(c.cfg.AllowedTags) == 0 {
		return true
	}
	return slices.ContainsFunc(c.cfg.AllowedTags, func(t string) bool { return equalFold(t, tag) })
}

func (c *Controller) OnStatusNotification(_ string, r *core.StatusNotificationRequest) (*core.StatusNotificationConfirmation, error) {
	if r.ConnectorId == 1 {
		c.mu.Lock()
		if r.Timestamp != nil && r.Timestamp.Year() > 2020 {
			ts := r.Timestamp.Time
			if !c.st.lastStatusTS.IsZero() && ts.Before(c.st.lastStatusTS) {
				// replayed from the box's queue after a newer one: history, not the current state
				c.mu.Unlock()
				c.log.Event("status_stale", "status", string(r.Status), "stamp", ts.Format(time.RFC3339))
				return core.NewStatusNotificationConfirmation(), nil
			}
			c.st.lastStatusTS = ts
		}
		old := c.st.status
		c.st.status = r.Status
		dropped := false
		if (r.Status == core.ChargePointStatusAvailable || r.Status == core.ChargePointStatusPreparing) && c.st.txID != 0 {
			// Available (unplugged) and Preparing (plugged in, waiting for a start) mean: no session on
			// the connector. A session we still hold then ended without a StopTransaction we could match
			// (2026-11-28: held since the day before, so the next plug-in got no RemoteStart). A status
			// stamped before our session's start is history and changes nothing.
			at := c.stamp(r.Timestamp)
			if !at.Before(c.st.txSince) {
				reason := "Other"
				if r.Status == core.ChargePointStatusAvailable {
					reason = string(core.ReasonEVDisconnected)
				}
				c.dropSessionLocked("status "+string(r.Status), at, reason)
				dropped = true
			}
		}
		if r.Status == core.ChargePointStatusAvailable {
			// unplugged: a card stop ends here, the next car starts fresh
			c.st.userStopped = false
			c.st.phases = 0
			c.st.restartTries = 0
			c.st.resumeIdx = -1
			c.st.problem = ""
			// the box sends its pilot report (cpChargingParameterRpt) only while a car is plugged in,
			// so the last one would show "car connected, 16 A offered" until the next car (2026-11-27)
			c.st.params.CarState = "A"
			c.st.params.PilotA = 0
			c.st.params.Duty = 0
			c.st.params.TransactionID = 0
		}
		c.mu.Unlock()
		if dropped {
			c.save()
		}
		if old != r.Status {
			c.log.Event("status", "status", string(r.Status), "error", string(r.ErrorCode), "info", r.Info)
		}
		c.poke()
	}
	return core.NewStatusNotificationConfirmation(), nil
}

func (c *Controller) OnStartTransaction(_ string, r *core.StartTransactionRequest) (*core.StartTransactionConfirmation, error) {
	ok := c.tagAllowed(r.IdTag)
	c.mu.Lock()
	// a session the box started while it had no connection to us (card from its own local list)
	// is already charging: refusing it afterwards only stops the car (box test 2026-11-22)
	offline := r.Timestamp != nil && r.Timestamp.Year() > 2020 && !c.st.connectedAt.IsZero() &&
		r.Timestamp.Before(c.st.connectedAt.Add(-2*time.Second))
	if offline && !ok {
		ok = true
		c.log.Event("offline_session_accepted", "id_tag", r.IdTag)
	}
	c.st.nextTxID++
	tx := c.st.nextTxID
	if ok {
		c.st.txID = tx
		c.st.txSince = c.stamp(r.Timestamp)
		c.st.phases = 0
		c.st.restarting = false
		c.st.restartTries = 0
		c.st.needProfile = true // apply the current limit to the new session at once
		c.openSessionLocked(tx, c.stamp(r.Timestamp), float64(r.MeterStart), c.sessionCard(r.IdTag), false)
	}
	c.mu.Unlock()
	if ok {
		c.save()
	}
	c.log.Event("session_start", "tx", tx, "id_tag", r.IdTag, "meter_wh", r.MeterStart, "accepted", ok)
	st := types.AuthorizationStatusAccepted
	if !ok {
		st = types.AuthorizationStatusInvalid
	}
	c.poke()
	return core.NewStartTransactionConfirmation(types.NewIdTagInfo(st), tx), nil
}

func (c *Controller) OnStopTransaction(_ string, r *core.StopTransactionRequest) (*core.StopTransactionConfirmation, error) {
	c.mu.Lock()
	// a card tap on the box ends the session (reason Local): that means "stop" until unplug or a
	// start from HA/API. It wins over our own restart, which ends sessions with reason Remote.
	byUser := r.Reason == core.ReasonLocal || (r.Reason == "" && r.IdTag != "" && r.IdTag != c.cfg.IdTag)
	if byUser {
		c.st.userStopped = true
		if c.st.restarting {
			c.st.restarting = false
			c.st.resumeIdx = -1
			c.log.Event("restart_cancelled", "why", "stopped by card")
		}
	}
	tx, stopAt := r.TransactionId, c.stamp(r.Timestamp)
	if c.st.txID != 0 && tx != c.st.txID && !stopAt.Before(c.st.txSince) {
		// The box ended the running session under another id. Seen 2026-11-28: its StartTransaction
		// reached a freshly restarted bridge and was answered with id X, the box kept its own local
		// id 1 and sent StopTransaction 1. One connector, and the stop is newer than our session's
		// start: it is ours. (An older stop is a replay from the box's queue and leaves it alone.)
		c.log.Event("stop_id_mismatch", "box_tx", tx, "tx", c.st.txID)
		c.st.markEnded(tx)
		tx = c.st.txID
	}
	if c.st.txID == tx {
		c.st.txID = 0
	}
	c.st.markEnded(tx)
	if c.st.txProfileTx == tx || c.st.txProfileTx == r.TransactionId {
		// the box drops a TxProfile with its session: the default profile must carry the limit again
		c.st.txProfileTx = 0
		c.st.needProfile = true
	}
	c.st.verifying = false
	c.closeSessionLocked(tx, stopAt, float64(r.MeterStop), string(r.Reason), r.IdTag)
	c.mu.Unlock()
	c.save()
	c.log.Event("session_stop", "tx", tx, "box_tx", r.TransactionId, "reason", string(r.Reason), "id_tag", r.IdTag,
		"meter_wh", r.MeterStop, "by_user", byUser)
	c.poke()
	conf := core.NewStopTransactionConfirmation()
	if r.IdTag != "" {
		conf.IdTagInfo = types.NewIdTagInfo(types.AuthorizationStatusAccepted)
	}
	return conf, nil
}

func (c *Controller) OnMeterValues(_ string, r *core.MeterValuesRequest) (*core.MeterValuesConfirmation, error) {
	c.mu.Lock()
	for _, mv := range r.MeterValue {
		for _, sv := range mv.SampledValue {
			v, err := parseFloat(sv.Value)
			if err != nil {
				continue
			}
			idx := phaseIndex(sv.Phase)
			switch sv.Measurand {
			case types.MeasurandCurrentImport:
				if idx >= 0 {
					c.st.currents[idx] = v
				}
			case types.MeasurandVoltage:
				if idx >= 0 {
					c.st.voltages[idx] = v
				}
			case types.MeasurandPowerActiveImport:
				if sv.Phase == "" {
					if sv.Unit == types.UnitOfMeasureKW {
						v *= 1000
					}
					c.st.powerW = v
				}
			case types.MeasurandEnergyActiveImportRegister, "":
				if sv.Unit == types.UnitOfMeasureKWh {
					v *= 1000
				}
				c.st.energyWh = v
			}
		}
	}
	if r.TransactionId != nil {
		c.adoptTxLocked(*r.TransactionId, "meter values")
	}
	if o := c.st.openSess; o != nil && o.MeterStartWh < 0 && c.st.energyWh > 0 {
		o.MeterStartWh = c.st.energyWh
	}
	// phases: count while a session runs, keep the highest seen (safe side for §14a)
	if c.st.txID != 0 {
		if n := control.CountPhases(c.st.currents[:], 1.5); n > c.st.phases {
			c.st.phases = n
			c.log.Event("phases", "phases", n)
		}
	}
	c.mu.Unlock()
	c.poke()
	return core.NewMeterValuesConfirmation(), nil
}

// adoptTxLocked takes over a session the bridge doesn't know: the bridge restarted (crash, update, Pi
// reboot) while the box kept charging. The box's reports carry the transaction, so limits, verification
// and resume work for it again. Whether our TxProfile from before is still installed is unknown, so the
// limits go as a TxProfile for this session: it replaces ours and outranks the default either way.
func (c *Controller) adoptTxLocked(tx int, from string) {
	s := &c.st
	if tx == 0 || s.txID != 0 || s.wasEnded(tx) {
		return
	}
	switch s.status {
	case core.ChargePointStatusCharging, core.ChargePointStatusSuspendedEV, core.ChargePointStatusSuspendedEVSE:
	default:
		return
	}
	s.txID = tx
	s.txSince = c.now()
	s.txProfileTx = tx
	s.needProfile = true
	s.phases = 0
	mw := s.energyWh
	if mw <= 0 {
		mw = -1 // filled in by the next meter value
	}
	c.openSessionLocked(tx, c.now(), mw, "", true)
	c.log.Event("session_adopted", "tx", tx, "from", from, "status", string(s.status))
}

func (c *Controller) OnDataTransfer(_ string, r *core.DataTransferRequest) (*core.DataTransferConfirmation, error) {
	if r.VendorId == enplus.VendorID {
		switch r.MessageId {
		case enplus.MsgChargingParams:
			if p, err := enplus.ParseChargingParams(r.Data); err == nil {
				c.mu.Lock()
				old := c.st.params
				c.st.params = p
				c.st.paramsAt = c.now()
				c.adoptTxLocked(p.TransactionID, "pilot report")
				c.mu.Unlock()
				if old.PilotA != p.PilotA || old.CarState != p.CarState {
					c.log.Event("pilot", "pilot_a", p.PilotA, "car_state", p.CarState, "tx", p.TransactionID)
				}
				c.poke()
			}
		case enplus.MsgEsp32Info:
			if e, err := enplus.ParseEsp32Info(r.Data); err == nil {
				c.mu.Lock()
				c.st.rssi = e.RSSI
				c.mu.Unlock()
				c.log.Event("box_wifi", "rssi", e.RSSI)
			}
		}
	}
	return core.NewDataTransferConfirmation(core.DataTransferStatusAccepted), nil
}

// ---------------------------------------------------------------- box configuration (for HA)

// GetConfiguration reads configuration keys from the box (all keys if none given).
func (c *Controller) GetConfiguration(keys []string) ([]core.ConfigurationKey, error) {
	cp := c.Snapshot().StationID
	type res struct {
		r   *core.GetConfigurationConfirmation
		err error
	}
	ch := make(chan res, 1)
	if err := c.cs.GetConfiguration(cp, func(r *core.GetConfigurationConfirmation, err error) { ch <- res{r, err} }, keys); err != nil {
		return nil, err
	}
	select {
	case x := <-ch:
		if x.err != nil {
			return nil, x.err
		}
		return x.r.ConfigurationKey, nil
	case <-time.After(30 * time.Second):
		return nil, errTimeout
	}
}

// ChangeConfiguration writes one key; returns the box's answer.
func (c *Controller) ChangeConfiguration(key, value string) (string, error) {
	cp := c.Snapshot().StationID
	ch := make(chan string, 1)
	if err := c.cs.ChangeConfiguration(cp, func(r *core.ChangeConfigurationConfirmation, err error) { ch <- statusOf(r, err) }, key, value); err != nil {
		return "", err
	}
	select {
	case s := <-ch:
		c.log.Event("box_config", "key", key, "value", value, "status", s)
		return s, nil
	case <-time.After(30 * time.Second):
		return "", errTimeout
	}
}

// Reset reboots the box ("Soft" or "Hard").
func (c *Controller) Reset(kind string) (string, error) {
	cp := c.Snapshot().StationID
	ch := make(chan string, 1)
	if err := c.cs.Reset(cp, func(r *core.ResetConfirmation, err error) { ch <- statusOf(r, err) }, core.ResetType(kind)); err != nil {
		return "", err
	}
	select {
	case s := <-ch:
		c.log.Event("box_reset", "type", kind, "status", s)
		return s, nil
	case <-time.After(30 * time.Second):
		return "", errTimeout
	}
}

// ---------------------------------------------------------------- persistence

func (c *Controller) load() {
	if c.cfg.StateFile == "" {
		return
	}
	b, err := os.ReadFile(c.cfg.StateFile)
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(b, &p) != nil {
		return
	}
	if p.Mode != "" {
		c.st.mode = p.Mode
	}
	c.st.userMaxA = p.UserMaxA
	c.st.resumeMethod = p.ResumeMethod
	for _, a := range p.StepsSeen {
		c.st.stepsSeen[a] = true
	}
	for _, a := range p.StepsNot {
		if !c.st.stepsSeen[a] {
			c.st.stepsNot[a] = true
		}
	}
	c.st.sessions = p.Sessions
	c.st.openSess = p.OpenSession
}

func (c *Controller) save() {
	if c.cfg.StateFile == "" {
		return
	}
	c.mu.Lock()
	p := persisted{Mode: c.st.mode, UserMaxA: c.st.userMaxA, ResumeMethod: c.st.resumeMethod,
		StepsSeen: sortedKeys(c.st.stepsSeen), StepsNot: sortedKeys(c.st.stepsNot),
		Sessions: c.sessionsLocked()}
	if c.st.openSess != nil {
		o := *c.st.openSess
		p.OpenSession = &o
	}
	c.mu.Unlock()
	b, _ := json.MarshalIndent(p, "", " ")
	tmp := c.cfg.StateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o640) == nil {
		_ = os.Rename(tmp, c.cfg.StateFile)
	}
}
