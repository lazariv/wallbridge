// Package eebus is the Steuerbox side: an EEBus "Controllable System" for the use case LPC
// (Limitation of Power Consumption, §14a EnWG). The Steuerbox (Energy Guard) writes a power limit
// and sends a heartbeat; this package turns that into the grid limit the box controller applies.
//
// It uses the same EEBus stack as evcc (forks pinned in go.mod). It can take over evcc's identity:
// with evcc's certificate/key (so the SKI registered with the grid operator stays the same), its SHIP
// ID and evcc's default vendor/brand/model/mDNS name, the Steuerbox sees no difference between evcc
// and the bridge. Without evcc, CreateIdentity makes a new certificate.
//
// LPC rules implemented (numbers refer to the LPC specification, as also used by evcc):
//   - LPC-031: a heartbeat is missing after 120 s.
//   - LPC-911: heartbeat lost -> failsafe state: apply the failsafe limit (default 4.2 kW).
//     This also applies right after start, until the Steuerbox's heartbeat is seen.
//   - LPC-921: while the heartbeat stays away, keep the failsafe limit.
//   - LPC-916: the failsafe state ends on a heartbeat plus a following limit write; without a
//     write, it ends 120 s after the heartbeat returned.
//   - LPC-914: an active limit applies until released or until its duration has run out.
package eebus

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	eebusapi "github.com/enbility/eebus-go/api"
	"github.com/enbility/eebus-go/service"
	ucapi "github.com/enbility/eebus-go/usecases/api"
	cslpc "github.com/enbility/eebus-go/usecases/cs/lpc"
	cslpp "github.com/enbility/eebus-go/usecases/cs/lpp"
	shipapi "github.com/enbility/ship-go/api"
	"github.com/enbility/ship-go/cert"
	"github.com/enbility/ship-go/mdns"
	spineapi "github.com/enbility/spine-go/api"
	"github.com/enbility/spine-go/model"
	"github.com/enbility/spine-go/spine"

	"github.com/lazariv/wallbridge/internal/box"
	"github.com/lazariv/wallbridge/internal/eventlog"
)

type Config struct {
	Port         int    // 4712 (evcc's default)
	CertFile     string // EEBus certificate (PEM): evcc's, or one from CreateIdentity
	KeyFile      string // and key
	Certificate  *tls.Certificate
	ShipID       string   // SHIP ID; evcc's ("EVCC-" + 16 hex digits) when taking over its identity
	MdnsName     string   // mDNS name, default EVCC_HEMS_01 like evcc
	Vendor       string   // "EVCC" keeps the identity the Steuerbox was paired with
	Brand        string   // "EVCC"
	Model        string   // "HEMS"
	SteuerboxSKI string   // the Steuerbox to trust (40 hex digits)
	Interfaces   []string // network interfaces for mDNS ("" = all)
	// MdnsSelection: default (0) uses Avahi if running (Raspberry Pi OS), else Go zeroconf.
	// Tests use mdns.MdnsProviderSelectionTestSetup with an in-memory provider.
	MdnsSelection mdns.MdnsProviderSelection

	FailsafeLimitW   float64       // failsafe consumption limit (the Steuerbox may overwrite it), 4200
	FailsafeDuration time.Duration // failsafe duration minimum, 2 h
	NominalMaxW      float64       // contractual consumption nominal max (box: 11 kW)

	HeartbeatTimeout time.Duration // LPC-031: 120 s
	ReleaseTimeout   time.Duration // LPC-921/916: 120 s
	Tick             time.Duration // state machine interval, 1 s
	HeartbeatSend    time.Duration // own heartbeat interval in the EEBus config, 4 s like evcc
}

func (c *Config) defaults() {
	if c.Port == 0 {
		c.Port = 4712
	}
	if c.Vendor == "" {
		c.Vendor = "EVCC"
	}
	if c.Brand == "" {
		c.Brand = "EVCC"
	}
	if c.Model == "" {
		c.Model = "HEMS"
	}
	if c.MdnsName == "" {
		c.MdnsName = "EVCC_HEMS_01"
	}
	if c.FailsafeLimitW == 0 {
		c.FailsafeLimitW = 4200
	}
	if c.FailsafeDuration == 0 {
		c.FailsafeDuration = 2 * time.Hour
	}
	if c.NominalMaxW == 0 {
		c.NominalMaxW = 11000
	}
	if c.HeartbeatTimeout == 0 {
		c.HeartbeatTimeout = 120 * time.Second
	}
	if c.ReleaseTimeout == 0 {
		c.ReleaseTimeout = 120 * time.Second
	}
	if c.Tick == 0 {
		c.Tick = time.Second
	}
	if c.HeartbeatSend == 0 {
		c.HeartbeatSend = 4 * time.Second
	}
}

// State of the LPC state machine.
const (
	StateFailsafe = "failsafe"
	StateNormal   = "normal"  // no limit
	StateLimited  = "limited" // the Steuerbox's limit applies
	// StateNotCommissioned: no Steuerbox configured (steuerbox_ski empty). There is no §14a
	// obligation yet, so no failsafe either: charging is not limited.
	StateNotCommissioned = "not commissioned"
)

// Status for Home Assistant and the HTTP API.
type Status struct {
	SKI             string  `json:"ski"`
	SteuerboxSKI    string  `json:"steuerbox_ski"`
	Connected       bool    `json:"connected"`
	State           string  `json:"state"`
	HeartbeatAgeS   float64 `json:"heartbeat_age_s"` // -1 = never
	LimitActive     bool    `json:"limit_active"`
	LimitW          float64 `json:"limit_w"`
	LimitDurationS  float64 `json:"limit_duration_s"` // 0 = no end
	FailsafeLimitW  float64 `json:"failsafe_limit_w"`
	FailsafeMinS    float64 `json:"failsafe_duration_min_s"`
	EffectiveActive bool    `json:"effective_active"`
	EffectiveW      float64 `json:"effective_w"`
}

// Sink receives every change of the limit that applies.
type Sink func(box.GridLimit)

type EEBus struct {
	cfg  Config
	log  *eventlog.Log
	sink Sink
	svc  *service.Service
	lpc  ucapi.CsLPCInterface
	lpp  ucapi.CsLPPInterface
	ski  string
	now  func() time.Time
	quit chan struct{}

	// data orders our use of eebus-go's local data (limits, failsafe values) with the writes the
	// Steuerbox makes to it. eebus-go hands out copies that share memory with its own data, and
	// applies a write in whichever goroutine gives the last approval (LPC and LPP both approve every
	// write on the shared LoadControl and DeviceConfiguration features). Every read and every
	// approval of ours holds this lock, so each read is ordered before the writes that follow it.
	// Lock order: data before mu, never the other way round.
	data sync.Mutex

	mu               sync.Mutex
	connected        bool
	state            string
	stateSince       time.Time
	lastHeartbeat    time.Time
	heartbeatBack    time.Time
	limit            ucapi.LoadLimit
	limitReceived    time.Time
	limitActivatedAt time.Time
	failsafeW        float64
	failsafeMin      time.Duration
	applied          box.GridLimit
	appliedSet       bool
}

// New prepares the EEBus service; Start opens the port.
func New(cfg Config, log *eventlog.Log, sink Sink) (*EEBus, error) {
	cfg.defaults()
	var certificate tls.Certificate
	switch {
	case cfg.Certificate != nil:
		certificate = *cfg.Certificate
	case cfg.CertFile != "" && cfg.KeyFile != "":
		c, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("eebus certificate: %w", err)
		}
		certificate = c
	default:
		return nil, fmt.Errorf("eebus: no certificate (cert_file/key_file)")
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return nil, err
	}
	ski, err := cert.SkiFromCertificate(leaf)
	if err != nil {
		return nil, fmt.Errorf("eebus certificate SKI: %w", err)
	}
	if cfg.ShipID == "" {
		cfg.ShipID = "WALLBRIDGE-" + strings.ToUpper(ski[:16])
	}
	e := &EEBus{cfg: cfg, log: log, sink: sink, ski: ski, now: time.Now, quit: make(chan struct{}),
		state: StateFailsafe, failsafeW: cfg.FailsafeLimitW, failsafeMin: cfg.FailsafeDuration}
	if cfg.SteuerboxSKI == "" {
		e.state = StateNotCommissioned
	}
	e.stateSince = e.now()

	conf, err := eebusapi.NewConfiguration(cfg.Vendor, cfg.Brand, cfg.Model, cfg.ShipID,
		[]shipapi.DeviceCategoryType{shipapi.DeviceCategoryTypeEnergyManagementSystem},
		model.DeviceTypeTypeEnergyManagementSystem,
		[]model.EntityTypeType{model.EntityTypeTypeCEM},
		cfg.Port, certificate, cfg.HeartbeatSend, nil, nil)
	if err != nil {
		return nil, err
	}
	conf.SetMdnsProviderSelection(cfg.MdnsSelection)
	conf.SetAlternateMdnsServiceName(cfg.MdnsName)
	conf.SetAlternateIdentifier(cfg.ShipID)
	if len(cfg.Interfaces) > 0 {
		conf.SetInterfaces(cfg.Interfaces)
	}

	e.svc = service.NewService(conf, e)
	e.svc.SetLogging(slogger{})
	if err := e.svc.Setup(); err != nil {
		return nil, err
	}
	// like evcc: the controllable system lives on its own CEM entity (address 2)
	dev := e.svc.LocalDevice()
	ent := spine.NewEntityLocal(dev, model.EntityTypeTypeCEM, []model.AddressEntityType{2}, 4*time.Second)
	dev.AddEntity(ent)
	e.lpc = cslpc.NewLPC(ent, e.onEvent)
	e.lpp = cslpp.NewLPP(ent, e.onEvent)
	if err := e.svc.AddUseCase(e.lpc); err != nil {
		return nil, err
	}
	if err := e.svc.AddUseCase(e.lpp); err != nil {
		return nil, err
	}

	if err := e.lpc.SetConsumptionNominalMax(cfg.NominalMaxW); err != nil {
		slog.Warn("eebus SetConsumptionNominalMax", "err", err)
	}
	if err := e.lpc.SetFailsafeConsumptionActivePowerLimit(cfg.FailsafeLimitW, true); err != nil {
		slog.Warn("eebus SetFailsafeConsumptionActivePowerLimit", "err", err)
	}
	if err := e.lpc.SetFailsafeDurationMinimum(cfg.FailsafeDuration, true); err != nil {
		slog.Warn("eebus SetFailsafeDurationMinimum", "err", err)
	}
	_ = e.lpp.SetProductionNominalMax(0) // no production at this connection point
	_ = e.lpp.SetFailsafeDurationMinimum(cfg.FailsafeDuration, true)

	if cfg.SteuerboxSKI != "" {
		e.svc.RegisterRemoteService(shipapi.NewServiceIdentity(strings.ToLower(cfg.SteuerboxSKI), "", ""))
	}
	return e, nil
}

// SKI of this bridge (the one registered with the grid operator).
func (e *EEBus) SKI() string { return e.ski }

// Service gives tests access to the EEBus service (between New and Start).
func (e *EEBus) Service() *service.Service { return e.svc }

// Start opens the EEBus port and announces the service; Run applies the state machine.
func (e *EEBus) Start() error {
	if err := e.svc.Start(); err != nil {
		return err
	}
	e.log.Event("eebus_start", "ski", e.ski, "ship_id", e.cfg.ShipID, "port", e.cfg.Port, "steuerbox_ski", e.cfg.SteuerboxSKI)
	return nil
}

func (e *EEBus) Run() {
	t := time.NewTicker(e.cfg.Tick)
	defer t.Stop()
	e.step()
	for {
		select {
		case <-e.quit:
			// the mDNS library can block on shutdown: give it 5 s, then go anyway
			done := make(chan struct{})
			go func() { e.svc.Shutdown(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				slog.Warn("eebus shutdown timed out")
			}
			return
		case <-t.C:
			e.refreshLimit(false) // converge on eebus-go's data even if an event was missed
			e.step()
		}
	}
}

func (e *EEBus) Stop() { close(e.quit) }

// ---------------------------------------------------------------- the LPC state machine

func (e *EEBus) step() {
	e.mu.Lock()
	now := e.now()
	hbOK := !e.lastHeartbeat.IsZero() && now.Sub(e.lastHeartbeat) <= e.cfg.HeartbeatTimeout
	if !hbOK {
		e.heartbeatBack = time.Time{}
	}

	switch {
	case e.cfg.SteuerboxSKI == "":
		// no Steuerbox to trust: nothing below applies, and no limit is set
	case !hbOK && e.state != StateFailsafe:
		// LPC-911: heartbeat lost
		e.setStateLocked(StateFailsafe, "heartbeat missing")
	case e.state == StateFailsafe && hbOK:
		if e.heartbeatBack.IsZero() {
			e.heartbeatBack = now
			e.log.Event("lpc_heartbeat_back")
		}
		// LPC-916: leave on a limit written after entering failsafe, or after the release time
		if e.limitReceived.After(e.stateSince) || now.Sub(e.heartbeatBack) >= e.cfg.ReleaseTimeout {
			e.setStateLocked(StateNormal, "heartbeat back")
		}
	}

	if e.state != StateFailsafe && e.state != StateNotCommissioned {
		// LPC-914: is the Steuerbox's limit in force?
		active := e.limit.IsActive && (e.limit.Duration <= 0 || now.Sub(e.limitActivatedAt) < e.limit.Duration)
		switch {
		case active && e.state != StateLimited:
			e.setStateLocked(StateLimited, "limit active")
		case !active && e.state == StateLimited:
			why := "limit released"
			if e.limit.IsActive {
				why = "limit duration over"
				e.limit.IsActive = false
			}
			e.setStateLocked(StateNormal, why)
		}
	}

	want := box.GridLimit{}
	switch e.state {
	case StateFailsafe:
		want = box.GridLimit{Active: true, W: e.failsafeW, Source: "failsafe"}
	case StateLimited:
		want = box.GridLimit{Active: true, W: e.limit.Value, Source: "eebus"}
	}
	changed := !e.appliedSet || want != e.applied
	e.applied, e.appliedSet = want, true
	e.mu.Unlock()

	if changed && e.sink != nil {
		e.sink(want)
	}
}

func (e *EEBus) setStateLocked(s, why string) {
	if s == e.state {
		return
	}
	e.log.Event("lpc_state", "from", e.state, "to", s, "why", why, "failsafe_w", e.failsafeW, "limit_w", e.limit.Value)
	e.state = s
	e.stateSince = e.now()
}

// ---------------------------------------------------------------- events from eebus-go

func (e *EEBus) onEvent(ski string, _ spineapi.DeviceRemoteInterface, _ spineapi.EntityRemoteInterface, ev eebusapi.EventType) {
	switch ev {
	case cslpc.LimitWriteApprovalRequired:
		wrote, wroteActive := false, false
		e.data.Lock()
		for msg, l := range e.lpc.PendingConsumptionLimits() {
			if l.Value < 0 {
				e.lpc.ApproveOrDenyConsumptionLimit(msg, false, "negative limit")
				e.log.Event("lpc_limit_denied", "w", l.Value)
				continue
			}
			e.lpc.ApproveOrDenyConsumptionLimit(msg, true, "")
			wrote, wroteActive = true, wroteActive || l.IsActive
		}
		e.data.Unlock()
		if wrote {
			e.mu.Lock()
			e.markWriteLocked()
			e.mu.Unlock()
		}
		// No refreshLimit here: the write may not be applied yet (LPP's approval may still be
		// pending), so this would read the old limit. spine-go reports every applied write as a
		// data change, which arrives as DataUpdateLimit below, after the write.
		if wroteActive {
			// eebus-go treats a limit whose (old) end time has passed as inactive (LPC guideline
			// 2.2). A Steuerbox that writes an active limit without deleting an expired duration
			// would be read as "no limit": make that visible.
			time.AfterFunc(time.Second, func() {
				e.data.Lock()
				l, err := e.lpc.ConsumptionLimit()
				e.data.Unlock()
				if err == nil && !l.IsActive {
					e.log.Event("lpc_limit_readback_inactive", "w", l.Value, "duration_s", l.Duration.Seconds())
				}
			})
		}
	case cslpc.DataUpdateLimit:
		e.refreshLimit(true)
	case cslpc.ConfigurationWriteApprovalRequired:
		e.data.Lock()
		for msg := range e.lpc.PendingDeviceConfigurations() {
			e.lpc.ApproveOrDenyDeviceConfiguration(msg, true, "")
		}
		e.data.Unlock()
	case cslpp.ConfigurationWriteApprovalRequired:
		e.data.Lock()
		for msg := range e.lpp.PendingDeviceConfigurations() {
			e.lpp.ApproveOrDenyDeviceConfiguration(msg, true, "")
		}
		e.data.Unlock()
	case cslpp.LimitWriteApprovalRequired:
		// no production here: accept feed-in limits (<= 0) and ignore them
		e.data.Lock()
		for msg, l := range e.lpp.PendingProductionLimits() {
			e.lpp.ApproveOrDenyProductionLimit(msg, l.Value <= 0, "")
		}
		e.data.Unlock()
	case cslpc.DataUpdateFailsafeConsumptionActivePowerLimit:
		e.data.Lock()
		v, _, err := e.lpc.FailsafeConsumptionActivePowerLimit()
		e.data.Unlock()
		if err == nil {
			e.mu.Lock()
			e.failsafeW = v
			e.mu.Unlock()
			e.log.Event("lpc_failsafe_limit", "w", v)
		}
	case cslpc.DataUpdateFailsafeDurationMinimum:
		e.data.Lock()
		d, _, err := e.lpc.FailsafeDurationMinimum()
		e.data.Unlock()
		if err == nil {
			e.mu.Lock()
			e.failsafeMin = d
			e.mu.Unlock()
			e.log.Event("lpc_failsafe_duration", "s", d.Seconds())
		}
	case cslpc.DataUpdateHeartbeat, cslpp.DataUpdateHeartbeat:
		e.mu.Lock()
		first := e.lastHeartbeat.IsZero()
		e.lastHeartbeat = e.now()
		e.mu.Unlock()
		if first {
			e.log.Event("lpc_heartbeat_first", "ski", ski)
		}
	}
}

// markWriteLocked notes that the Steuerbox wrote a limit (LPC-916 leaves failsafe on a write).
func (e *EEBus) markWriteLocked() { e.limitReceived = e.now() }

// refreshLimit reads the limit from eebus-go's local data, which is the authority. Events can
// arrive in parallel and out of order, so the value is always read inside the lock rather than
// taken from the event: whichever runs last sees the newest data.
// written=true: a write or data update happened, so a duration (reported as time left) restarts.
func (e *EEBus) refreshLimit(written bool) {
	e.data.Lock() // held to the end: two refreshes apply their reads in the order they made them
	defer e.data.Unlock()
	e.mu.Lock()
	l, err := e.lpc.ConsumptionLimit()
	if err != nil {
		e.mu.Unlock()
		return
	}
	now := e.now()
	changed := l.IsActive != e.limit.IsActive || l.Value != e.limit.Value
	if !written && !changed {
		e.mu.Unlock()
		return
	}
	if written || changed {
		e.limitActivatedAt = now
		if written {
			e.limitReceived = now
		}
	}
	old := e.limit
	e.limit = l
	e.mu.Unlock()
	if changed || old.Duration != l.Duration && written {
		e.log.Event("lpc_limit", "active", l.IsActive, "w", l.Value, "duration_s", round1(l.Duration.Seconds()))
	}
}

// Status for HA and the API.
func (e *EEBus) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	age := -1.0
	if !e.lastHeartbeat.IsZero() {
		age = e.now().Sub(e.lastHeartbeat).Seconds()
	}
	return Status{SKI: e.ski, SteuerboxSKI: e.cfg.SteuerboxSKI, Connected: e.connected, State: e.state,
		HeartbeatAgeS: round1(age), LimitActive: e.limit.IsActive, LimitW: e.limit.Value,
		LimitDurationS: e.limit.Duration.Seconds(), FailsafeLimitW: e.failsafeW, FailsafeMinS: e.failsafeMin.Seconds(),
		EffectiveActive: e.applied.Active, EffectiveW: e.applied.W}
}

// ---------------------------------------------------------------- service callbacks

func (e *EEBus) RemoteServiceConnected(_ eebusapi.ServiceInterface, id shipapi.ServiceIdentity) {
	e.mu.Lock()
	e.connected = true
	e.mu.Unlock()
	e.log.Event("steuerbox_connected", "ski", id.SKI)
}

func (e *EEBus) RemoteServiceDisconnected(_ eebusapi.ServiceInterface, id shipapi.ServiceIdentity) {
	e.mu.Lock()
	e.connected = false
	e.mu.Unlock()
	e.log.Event("steuerbox_disconnected", "ski", id.SKI)
}

func (e *EEBus) VisibleRemoteMdnsServicesUpdated(eebusapi.ServiceInterface, []shipapi.RemoteMdnsService) {
}
func (e *EEBus) ServiceUpdated(shipapi.ServiceIdentity) {}
func (e *EEBus) ServicePairingDetailUpdate(id shipapi.ServiceIdentity, d *shipapi.ConnectionStateDetail) {
	if d != nil {
		slog.Debug("eebus pairing", "ski", id.SKI, "state", d.State())
	}
}
func (e *EEBus) ServiceAutoTrusted(eebusapi.ServiceInterface, shipapi.ServiceIdentity)              {}
func (e *EEBus) ServiceAutoTrustFailed(eebusapi.ServiceInterface, shipapi.ServiceIdentity, error)   {}
func (e *EEBus) ServiceAutoTrustRemoved(eebusapi.ServiceInterface, shipapi.ServiceIdentity, string) {}

// AllowWaitingForTrust: only the configured Steuerbox.
func (e *EEBus) AllowWaitingForTrust(id shipapi.ServiceIdentity) bool {
	return strings.EqualFold(id.SKI, e.cfg.SteuerboxSKI)
}

// ---------------------------------------------------------------- logging bridge

type slogger struct{}

func (slogger) Trace(args ...interface{})            {}
func (slogger) Tracef(string, ...interface{})        {}
func (slogger) Debug(args ...interface{})            { slog.Debug("eebus " + fmt.Sprint(args...)) }
func (slogger) Debugf(f string, args ...interface{}) { slog.Debug("eebus " + fmt.Sprintf(f, args...)) }
func (slogger) Info(args ...interface{})             { slog.Info("eebus " + fmt.Sprint(args...)) }
func (slogger) Infof(f string, args ...interface{})  { slog.Info("eebus " + fmt.Sprintf(f, args...)) }
func (slogger) Error(args ...interface{})            { slog.Error("eebus " + fmt.Sprint(args...)) }
func (slogger) Errorf(f string, args ...interface{}) { slog.Error("eebus " + fmt.Sprintf(f, args...)) }
func round1(x float64) float64                       { return float64(int64(x*10)) / 10 }
