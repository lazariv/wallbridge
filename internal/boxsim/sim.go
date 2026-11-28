// Package boxsim simulates the EN+ AC011K (AXITEC AXIbox) as seen in its logs, so the bridge can
// be tested without the real box:
//   - with jumper CN7 in the ESP32 position a session needs RemoteStartTransaction or a card;
//   - TxDefaultProfile limits apply within a short delay; requests between 0 and MinA give MinA,
//     and a request between two of the box's current steps gives the lower step;
//   - after a 0 A profile the pilot stays at 0 for the rest of the session (NoResumeAfterZero);
//     which resume method works is configurable (the real one is still unknown);
//   - a card tap during a session ends it (StopTransaction, reason Local);
//   - Current.Offered always says 16 A; the truth is the EN+ cpChargingParameterRpt.
package boxsim

import (
	"fmt"
	"math"
	"sync"
	"time"

	ocpp16 "github.com/lorenzodonini/ocpp-go/ocpp1.6"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/localauth"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/remotetrigger"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/smartcharging"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/types"
	"github.com/lorenzodonini/ocpp-go/ws"

	"github.com/lazariv/wallbridge/internal/enplus"
)

// Car is the plugged-in vehicle.
type Car struct {
	Phases   int     // 1, 2 or 3
	MaxA     float64 // on-board charger limit per phase
	Full     bool    // battery full: draws only ClimateA while Climate is on
	Climate  bool
	ClimateA float64
}

// Quirks of the box's firmware.
type Quirks struct {
	MinA               float64       // 8 on the real box
	MaxA               float64       // 16
	NoResumeAfterZero  bool          // true on the real box
	ResumeBy           string        // "txprofile", "restart", "availability" or "" (only unplugging helps)
	RestartInFinishing bool          // accepts RemoteStart while the car stays plugged in after a stop
	ApplyDelay         time.Duration // profile -> pilot
	Report             time.Duration // MeterValues + cpChargingParameterRpt interval (10 s on the real box)
	Steps              []float64     // pilot steps the box can set, rounded down to (real box: 8, 10, 13, 16)
}

func RealBox() Quirks {
	return Quirks{MinA: 8, MaxA: 16, NoResumeAfterZero: true, ResumeBy: "restart", RestartInFinishing: true,
		ApplyDelay: 5 * time.Second, Report: 10 * time.Second, Steps: []float64{8, 10, 13, 16}}
}

type Sim struct {
	ID  string
	URL string
	Q   Quirks

	cp      ocpp16.ChargePoint
	mu      sync.Mutex
	life    sync.RWMutex // sends hold it shared; Stop holds it exclusively (ocpp-go panics on send after Stop)
	running bool

	car          *Car
	status       core.ChargePointStatus
	txID         int
	defaultLimit float64 // TxDefaultProfile, -1 = none
	txLimit      float64 // TxProfile for the running transaction, -1 = none
	applied      float64 // limit in force after ApplyDelay
	latched      bool    // pilot stuck at 0 (NoResumeAfterZero)
	inoperative  bool
	pilotA       float64
	drawA        float64
	energyWh     float64
	config       map[string]string
	localList    map[string]bool
	stopCh       chan struct{}
	Log          func(string)
}

func New(id, url string, q Quirks) *Sim {
	s := &Sim{ID: id, URL: url, Q: q, status: core.ChargePointStatusAvailable, defaultLimit: -1, txLimit: -1,
		applied: -1, config: map[string]string{"HeartbeatInterval": "60", "MeterValueSampleInterval": "10",
			"LocalAuthorizeOffline": "true", "AllowOfflineTxForUnknownId": "false", "AuthorizeRemoteTxRequests": "false"},
		localList: map[string]bool{}, Log: func(string) {}}
	return s
}

// Start connects to the central system and begins reporting.
func (s *Sim) Start() error {
	// reconnect after 1-2 s like the real box (4-5 s in the box test), not ocpp-go's 10-25 s
	wsc := ws.NewClient()
	tc := ws.NewClientTimeoutConfig()
	tc.RetryBackOffWaitMinimum = time.Second
	tc.RetryBackOffRandomRange = 1
	wsc.SetTimeoutConfig(tc)
	cp := ocpp16.NewChargePoint(s.ID, nil, wsc)
	cp.SetCoreHandler(s)
	cp.SetSmartChargingHandler(s)
	cp.SetRemoteTriggerHandler(s)
	cp.SetLocalAuthListHandler(s)
	if err := cp.Start(s.URL); err != nil {
		return err
	}
	s.life.Lock()
	s.cp = cp
	s.running = true
	s.life.Unlock()
	var bootErr error
	s.withCP(func(cp ocpp16.ChargePoint) {
		_, bootErr = cp.BootNotification("AC011K-AU-25", "EN+", func(r *core.BootNotificationRequest) {
			r.FirmwareVersion = "sim"
		})
	})
	if bootErr != nil {
		return bootErr
	}
	s.mu.Lock()
	st := s.status
	s.stopCh = make(chan struct{})
	s.mu.Unlock()
	s.sendStatus(0, core.ChargePointStatusAvailable)
	s.sendStatus(1, st)
	go s.send(enplus.MsgEsp32Info, map[string]interface{}{"nodetype": "root", "rssi": -49, "fatfs_status": 0})
	go s.loop()
	return nil
}

// Stop disconnects (like a WiFi drop or reboot). State in the box survives unless Reboot is used.
func (s *Sim) Stop() {
	s.mu.Lock()
	if s.stopCh != nil {
		close(s.stopCh)
		s.stopCh = nil
	}
	s.mu.Unlock()
	s.life.Lock()
	cp := s.cp
	s.cp = nil // a second Stop must not stop the client again (ocpp-go panics)
	s.running = false
	s.life.Unlock()
	if cp != nil {
		cp.Stop()
	}
}

// withCP runs f with the connection unless the box is stopped.
func (s *Sim) withCP(f func(cp ocpp16.ChargePoint)) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.running && s.cp != nil {
		f(s.cp)
	}
}

// Reboot forgets the installed profiles, like a power cycle.
func (s *Sim) Reboot() error {
	s.Stop()
	s.mu.Lock()
	s.defaultLimit, s.txLimit, s.applied, s.latched, s.inoperative = -1, -1, -1, false, false
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	return s.Start()
}

// ---------------------------------------------------------------- user actions

func (s *Sim) Plug(c Car) {
	s.mu.Lock()
	s.car = &c
	s.mu.Unlock()
	s.setStatus(core.ChargePointStatusPreparing)
}

func (s *Sim) Unplug() {
	s.mu.Lock()
	tx := s.txID
	s.car = nil
	s.txID = 0
	s.latched = false
	s.txLimit = -1
	s.mu.Unlock()
	if tx != 0 {
		s.stopTx(tx, core.ReasonEVDisconnected, "")
	}
	s.setStatus(core.ChargePointStatusAvailable)
}

func (s *Sim) SetFull(full bool) {
	s.mu.Lock()
	if s.car != nil {
		s.car.Full = full
	}
	s.mu.Unlock()
}

func (s *Sim) SetClimate(on bool) {
	s.mu.Lock()
	if s.car != nil {
		s.car.Climate = on
	}
	s.mu.Unlock()
}

// TapCard: Authorize, then start (no session) or stop (session running), like the real box.
func (s *Sim) TapCard(tag string) {
	go func() {
		var conf *core.AuthorizeConfirmation
		err := fmt.Errorf("not connected")
		s.withCP(func(cp ocpp16.ChargePoint) { conf, err = cp.Authorize(tag) })
		if err != nil || conf.IdTagInfo == nil || conf.IdTagInfo.Status != types.AuthorizationStatusAccepted {
			s.Log("card rejected: " + tag)
			return
		}
		s.mu.Lock()
		tx, plugged := s.txID, s.car != nil
		s.mu.Unlock()
		if tx != 0 {
			// like the real box (2026-11-22): the pilot drops and is reported with the session
			// still open, then the StopTransaction follows
			s.mu.Lock()
			s.pilotA, s.drawA = 0, 0
			s.mu.Unlock()
			s.report()
			time.Sleep(s.Q.Report / 2)
			s.stopTx(tx, core.ReasonLocal, tag)
			s.setStatus(core.ChargePointStatusFinishing)
		} else if plugged {
			s.startTx(tag)
		}
	}()
}

// State for tests.
type State struct {
	Status  string
	TxID    int
	PilotA  float64
	DrawA   float64
	Phases  int
	PowerW  float64
	Latched bool
}

func (s *Sim) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	ph := 0
	if s.car != nil {
		ph = s.car.Phases
	}
	return State{Status: string(s.status), TxID: s.txID, PilotA: s.pilotA, DrawA: s.drawA, Phases: ph,
		PowerW: s.drawA * 230 * float64(ph), Latched: s.latched}
}

// ---------------------------------------------------------------- physics

func (s *Sim) loop() {
	s.mu.Lock()
	stop := s.stopCh
	s.mu.Unlock()
	t := time.NewTicker(s.Q.Report)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		st := s.step()
		s.report()
		if st != "" {
			s.setStatus(core.ChargePointStatus(st))
		}
	}
}

// step recomputes pilot and draw; returns a new status if it changed.
func (s *Sim) step() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	pilot := 0.0
	if s.car != nil && s.txID != 0 && !s.inoperative {
		limit := s.applied
		if limit < 0 {
			limit = s.Q.MaxA
		}
		switch {
		case limit <= 0:
			if s.Q.NoResumeAfterZero {
				s.latched = true
			}
		case s.latched:
		default:
			pilot = math.Min(math.Max(limit, s.Q.MinA), s.Q.MaxA)
			if len(s.Q.Steps) > 0 {
				// the real box rounds down to its next step (9 A -> 8 A)
				best := 0.0
				for _, v := range s.Q.Steps {
					if v <= pilot && v > best {
						best = v
					}
				}
				if best > 0 {
					pilot = best
				}
			}
		}
	}
	s.pilotA = pilot
	draw := 0.0
	if c := s.car; c != nil && pilot > 0 {
		switch {
		case !c.Full:
			draw = math.Min(pilot, c.MaxA)
		case c.Climate:
			draw = math.Min(pilot, c.ClimateA)
		}
	}
	s.drawA = draw
	if s.car != nil {
		s.energyWh += draw * 230 * float64(s.car.Phases) * s.Q.Report.Hours()
	}
	if s.txID == 0 || s.car == nil {
		return ""
	}
	want := core.ChargePointStatusSuspendedEV
	if draw > 0.5 {
		want = core.ChargePointStatusCharging
	}
	if want != s.status {
		return string(want)
	}
	return ""
}

func (s *Sim) report() {
	s.mu.Lock()
	ph := 0
	cpVolt := 1200
	if s.car != nil {
		ph = s.car.Phases
		cpVolt = 940
		if s.drawA > 0.5 {
			cpVolt = 640
		}
	}
	draw, pilot, tx, energy := s.drawA, s.pilotA, s.txID, s.energyWh
	s.mu.Unlock()

	now := types.NewDateTime(time.Now())
	var sv []types.SampledValue
	for i, p := range []types.Phase{types.PhaseL1, types.PhaseL2, types.PhaseL3} {
		a := 0.1
		if i < ph && draw > 0 {
			a = draw
		}
		sv = append(sv,
			types.SampledValue{Value: fmt.Sprintf("%.1f", a), Measurand: types.MeasurandCurrentImport, Phase: p, Unit: types.UnitOfMeasureA},
			types.SampledValue{Value: "230.0", Measurand: types.MeasurandVoltage, Phase: p, Unit: types.UnitOfMeasureV})
	}
	sv = append(sv,
		types.SampledValue{Value: "16.0", Measurand: types.MeasurandCurrentOffered, Unit: types.UnitOfMeasureA},
		types.SampledValue{Value: fmt.Sprintf("%.3f", draw*230*float64(ph)/1000), Measurand: types.MeasurandPowerActiveImport, Unit: types.UnitOfMeasureKW},
		types.SampledValue{Value: fmt.Sprintf("%.0f", energy), Measurand: types.MeasurandEnergyActiveImportRegister, Unit: types.UnitOfMeasureWh})
	s.withCP(func(cp ocpp16.ChargePoint) {
		_, _ = cp.MeterValues(1, []types.MeterValue{{Timestamp: now, SampledValue: sv}}, func(r *core.MeterValuesRequest) {
			if tx != 0 {
				r.TransactionId = &tx
			}
		})
	})
	s.send(enplus.MsgChargingParams, map[string]interface{}{"duty": enplus.DutyFor(pilot), "cpVolt": cpVolt,
		"transactionId": tx, "AMBTemp": 280, "lockStatus": 1})
}

func (s *Sim) send(msgID string, data map[string]interface{}) {
	s.withCP(func(cp ocpp16.ChargePoint) {
		_, _ = cp.DataTransfer(enplus.VendorID, func(r *core.DataTransferRequest) {
			r.MessageId = msgID
			r.Data = enplus.MarshalData(data)
		})
	})
}

func (s *Sim) setStatus(st core.ChargePointStatus) {
	s.mu.Lock()
	changed := s.status != st
	s.status = st
	s.mu.Unlock()
	if changed {
		s.sendStatus(1, st)
	}
}

func (s *Sim) sendStatus(conn int, st core.ChargePointStatus) {
	s.withCP(func(cp ocpp16.ChargePoint) {
		if cp.IsConnected() {
			_, _ = cp.StatusNotification(conn, core.NoError, st)
		}
	})
}

func (s *Sim) startTx(tag string) {
	s.mu.Lock()
	energy := int(s.energyWh)
	s.mu.Unlock()
	var conf *core.StartTransactionConfirmation
	err := fmt.Errorf("not connected")
	s.withCP(func(cp ocpp16.ChargePoint) {
		conf, err = cp.StartTransaction(1, tag, energy, types.NewDateTime(time.Now()))
	})
	if err != nil || conf.IdTagInfo == nil || conf.IdTagInfo.Status != types.AuthorizationStatusAccepted {
		s.Log("start refused")
		return
	}
	s.mu.Lock()
	s.txID = conf.TransactionId
	s.latched = false
	s.txLimit = -1
	s.recalcAppliedLocked()
	s.mu.Unlock()
	s.setStatus(core.ChargePointStatusSuspendedEV)
}

func (s *Sim) stopTx(tx int, reason core.Reason, tag string) {
	s.mu.Lock()
	energy := int(s.energyWh)
	if s.txID == tx {
		s.txID = 0
		s.txLimit = -1
		s.latched = false
	}
	s.mu.Unlock()
	s.withCP(func(cp ocpp16.ChargePoint) {
		_, _ = cp.StopTransaction(energy, types.NewDateTime(time.Now()), tx, func(r *core.StopTransactionRequest) {
			r.Reason = reason
			r.IdTag = tag
		})
	})
}

func (s *Sim) recalcAppliedLocked() {
	if s.txLimit >= 0 && s.txID != 0 {
		s.applied = s.txLimit
	} else {
		s.applied = s.defaultLimit
	}
}

// ---------------------------------------------------------------- central system -> box

func (s *Sim) OnSetChargingProfile(r *smartcharging.SetChargingProfileRequest) (*smartcharging.SetChargingProfileConfirmation, error) {
	p := r.ChargingProfile
	if p == nil || p.ChargingSchedule == nil || len(p.ChargingSchedule.ChargingSchedulePeriod) == 0 {
		return smartcharging.NewSetChargingProfileConfirmation(smartcharging.ChargingProfileStatusRejected), nil
	}
	limit := p.ChargingSchedule.ChargingSchedulePeriod[0].Limit
	s.mu.Lock()
	switch p.ChargingProfilePurpose {
	case types.ChargingProfilePurposeTxProfile:
		if s.txID == 0 || p.TransactionId != s.txID {
			s.mu.Unlock()
			return smartcharging.NewSetChargingProfileConfirmation(smartcharging.ChargingProfileStatusRejected), nil
		}
		s.txLimit = limit
		if limit > 0 && s.Q.ResumeBy == "txprofile" {
			s.latched = false
		}
	default:
		s.defaultLimit = limit
	}
	s.mu.Unlock()
	time.AfterFunc(s.Q.ApplyDelay, func() {
		s.mu.Lock()
		s.recalcAppliedLocked()
		s.mu.Unlock()
	})
	return smartcharging.NewSetChargingProfileConfirmation(smartcharging.ChargingProfileStatusAccepted), nil
}

func (s *Sim) OnClearChargingProfile(*smartcharging.ClearChargingProfileRequest) (*smartcharging.ClearChargingProfileConfirmation, error) {
	s.mu.Lock()
	s.defaultLimit, s.txLimit = -1, -1
	s.recalcAppliedLocked()
	s.mu.Unlock()
	return smartcharging.NewClearChargingProfileConfirmation(smartcharging.ClearChargingProfileStatusAccepted), nil
}

func (s *Sim) OnGetCompositeSchedule(*smartcharging.GetCompositeScheduleRequest) (*smartcharging.GetCompositeScheduleConfirmation, error) {
	return smartcharging.NewGetCompositeScheduleConfirmation(smartcharging.GetCompositeScheduleStatusRejected), nil
}

func (s *Sim) OnRemoteStartTransaction(r *core.RemoteStartTransactionRequest) (*core.RemoteStartTransactionConfirmation, error) {
	s.mu.Lock()
	ok := s.car != nil && s.txID == 0 &&
		(s.status == core.ChargePointStatusPreparing || (s.Q.RestartInFinishing && s.status == core.ChargePointStatusFinishing))
	s.mu.Unlock()
	if !ok {
		return core.NewRemoteStartTransactionConfirmation(types.RemoteStartStopStatusRejected), nil
	}
	go s.startTx(r.IdTag)
	return core.NewRemoteStartTransactionConfirmation(types.RemoteStartStopStatusAccepted), nil
}

func (s *Sim) OnRemoteStopTransaction(r *core.RemoteStopTransactionRequest) (*core.RemoteStopTransactionConfirmation, error) {
	s.mu.Lock()
	ok := s.txID != 0 && s.txID == r.TransactionId
	s.mu.Unlock()
	if !ok {
		return core.NewRemoteStopTransactionConfirmation(types.RemoteStartStopStatusRejected), nil
	}
	go func() {
		s.stopTx(r.TransactionId, core.ReasonRemote, "")
		s.setStatus(core.ChargePointStatusFinishing)
	}()
	return core.NewRemoteStopTransactionConfirmation(types.RemoteStartStopStatusAccepted), nil
}

func (s *Sim) OnChangeAvailability(r *core.ChangeAvailabilityRequest) (*core.ChangeAvailabilityConfirmation, error) {
	s.mu.Lock()
	s.inoperative = r.Type == core.AvailabilityTypeInoperative
	if !s.inoperative && s.Q.ResumeBy == "availability" {
		s.latched = false
	}
	s.mu.Unlock()
	return core.NewChangeAvailabilityConfirmation(core.AvailabilityStatusAccepted), nil
}

func (s *Sim) OnChangeConfiguration(r *core.ChangeConfigurationRequest) (*core.ChangeConfigurationConfirmation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.config[r.Key]; !ok {
		return core.NewChangeConfigurationConfirmation(core.ConfigurationStatusNotSupported), nil
	}
	s.config[r.Key] = r.Value
	return core.NewChangeConfigurationConfirmation(core.ConfigurationStatusAccepted), nil
}

func (s *Sim) OnGetConfiguration(r *core.GetConfigurationRequest) (*core.GetConfigurationConfirmation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []core.ConfigurationKey
	for k, v := range s.config {
		if len(r.Key) > 0 && !contains(r.Key, k) {
			continue
		}
		v := v
		keys = append(keys, core.ConfigurationKey{Key: k, Value: &v})
	}
	return core.NewGetConfigurationConfirmation(keys), nil
}

func (s *Sim) OnClearCache(*core.ClearCacheRequest) (*core.ClearCacheConfirmation, error) {
	return core.NewClearCacheConfirmation(core.ClearCacheStatusAccepted), nil
}

func (s *Sim) OnDataTransfer(*core.DataTransferRequest) (*core.DataTransferConfirmation, error) {
	return core.NewDataTransferConfirmation(core.DataTransferStatusUnknownMessageId), nil
}

func (s *Sim) OnReset(*core.ResetRequest) (*core.ResetConfirmation, error) {
	go func() { time.Sleep(100 * time.Millisecond); _ = s.Reboot() }()
	return core.NewResetConfirmation(core.ResetStatusAccepted), nil
}

func (s *Sim) OnUnlockConnector(*core.UnlockConnectorRequest) (*core.UnlockConnectorConfirmation, error) {
	return core.NewUnlockConnectorConfirmation(core.UnlockStatusNotSupported), nil
}

func (s *Sim) OnTriggerMessage(r *remotetrigger.TriggerMessageRequest) (*remotetrigger.TriggerMessageConfirmation, error) {
	switch string(r.RequestedMessage) {
	case core.StatusNotificationFeatureName:
		s.mu.Lock()
		st := s.status
		s.mu.Unlock()
		go s.sendStatus(1, st)
	case core.MeterValuesFeatureName:
		go s.report()
	default:
		return remotetrigger.NewTriggerMessageConfirmation(remotetrigger.TriggerMessageStatusNotImplemented), nil
	}
	return remotetrigger.NewTriggerMessageConfirmation(remotetrigger.TriggerMessageStatusAccepted), nil
}

func (s *Sim) OnGetLocalListVersion(*localauth.GetLocalListVersionRequest) (*localauth.GetLocalListVersionConfirmation, error) {
	return localauth.NewGetLocalListVersionConfirmation(1), nil
}

func (s *Sim) OnSendLocalList(r *localauth.SendLocalListRequest) (*localauth.SendLocalListConfirmation, error) {
	s.mu.Lock()
	for _, a := range r.LocalAuthorizationList {
		s.localList[a.IdTag] = true
	}
	s.mu.Unlock()
	return localauth.NewSendLocalListConfirmation(localauth.UpdateStatusAccepted), nil
}

func contains(list []string, k string) bool {
	for _, x := range list {
		if x == k {
			return true
		}
	}
	return false
}
