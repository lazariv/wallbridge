package box

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/types"
)

func status(st core.ChargePointStatus, at time.Time) *core.StatusNotificationRequest {
	return &core.StatusNotificationRequest{ConnectorId: 1, Status: st, ErrorCode: core.NoError, Timestamp: types.NewDateTime(at)}
}

// After a reconnect the box replays queued status messages, some days old (box test 2026-11-22).
// A message stamped before the last one applied is history, not the current state.
func TestStaleStatusIgnored(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	t1 := time.Date(2026, 11, 22, 12, 49, 21, 0, time.UTC)
	c.OnStatusNotification("x", status(core.ChargePointStatusFinishing, t1))
	c.OnStatusNotification("x", status(core.ChargePointStatusPreparing, t1.Add(-26*time.Hour)))
	if got := c.Snapshot().Status; got != string(core.ChargePointStatusFinishing) {
		t.Fatalf("status %q: a replayed older message was applied", got)
	}
	c.OnStatusNotification("x", status(core.ChargePointStatusCharging, t1.Add(time.Minute)))
	if got := c.Snapshot().Status; got != string(core.ChargePointStatusCharging) {
		t.Fatalf("status %q, want Charging", got)
	}
	// a reboot: the box's clock may have jumped, the order starts over
	c.OnBootNotification("x", &core.BootNotificationRequest{ChargePointModel: "36", ChargePointVendor: "EN+"})
	c.OnStatusNotification("x", status(core.ChargePointStatusPreparing, t1.Add(-time.Hour)))
	if got := c.Snapshot().Status; got != string(core.ChargePointStatusPreparing) {
		t.Fatalf("status %q after boot, want Preparing", got)
	}
}

// The box sends pilot reports only while a car is plugged in. After an unplug ("Available") the car
// state must not stay at the last report's "B, 16 A" (seen 2026-11-27 after plugOutGun).
func TestAvailableClearsCarState(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	t1 := time.Date(2026, 11, 27, 10, 6, 42, 0, time.UTC)
	c.OnStatusNotification("x", status(core.ChargePointStatusSuspendedEV, t1))
	c.OnDataTransfer("x", &core.DataTransferRequest{VendorId: "EN+", MessageId: "cpChargingParameterRpt",
		Data: `{"duty":267,"cpVolt":900,"transactionId":0,"ambTemp":20}`})
	s := c.Snapshot()
	if s.CarState != "B" || s.PilotA != 16 {
		t.Fatalf("after the pilot report: car %q pilot %v, want B 16 (test input wrong?)", s.CarState, s.PilotA)
	}
	c.OnStatusNotification("x", status(core.ChargePointStatusAvailable, t1.Add(4*time.Hour)))
	s = c.Snapshot()
	if s.CarState != "A" || s.PilotA != 0 {
		t.Fatalf("after Available: car %q pilot %v, want A 0", s.CarState, s.PilotA)
	}
}

// A session the box started with a card from its own list while it had no connection: accept it
// afterwards, refusing only stops the car. An online start with an unknown card stays refused.
func TestOfflineSessionAccepted(t *testing.T) {
	c := New(Config{Port: 1, AllowedTags: []string{"a1b2c3d4"}}, nil)
	now := time.Now()
	c.st.connectedAt = now
	offline, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "e5f6a7b8",
		Timestamp: types.NewDateTime(now.Add(-90 * time.Second))})
	if offline.IdTagInfo.Status != types.AuthorizationStatusAccepted {
		t.Fatalf("offline session: %s, want Accepted", offline.IdTagInfo.Status)
	}
	online, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "deadbeef",
		Timestamp: types.NewDateTime(now.Add(time.Second))})
	if online.IdTagInfo.Status != types.AuthorizationStatusInvalid {
		t.Fatalf("online unknown card: %s, want Invalid", online.IdTagInfo.Status)
	}
}

// A card stop during our own restart is still a user stop, and it cancels the restart.
func TestCardStopCancelsRestart(t *testing.T) {
	c := New(Config{Port: 1, AllowedTags: []string{"a1b2c3d4"}}, nil)
	c.st.txID = 5
	c.st.restarting = true
	c.OnStopTransaction("x", &core.StopTransactionRequest{TransactionId: 5, Reason: core.ReasonLocal, IdTag: "a1b2c3d4",
		Timestamp: types.NewDateTime(time.Now())})
	if !c.Snapshot().UserStopped || c.st.restarting {
		t.Fatalf("user_stopped %v, restarting %v: want true, false", c.Snapshot().UserStopped, c.st.restarting)
	}
	// our own RemoteStop (reason Remote) is not a user stop
	c2 := New(Config{Port: 1}, nil)
	c2.st.txID = 6
	c2.st.restarting = true
	c2.OnStopTransaction("x", &core.StopTransactionRequest{TransactionId: 6, Reason: core.ReasonRemote, IdTag: "wallbridge",
		Timestamp: types.NewDateTime(time.Now())})
	if c2.Snapshot().UserStopped {
		t.Fatal("our own restart was taken for a user stop")
	}
}

// Learned steps change the steps in use and survive a restart of the bridge (state.json).
func TestLearnedStepsPersist(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	c := New(Config{Port: 1, StateFile: file}, nil) // default settings: steps 8/10/13/16
	c.mu.Lock()
	c.learnStepsLocked(10, 12) // 12 A gave 10 A: 11 and 12 are not steps
	c.learnStepsLocked(12, 12) // ...but later the box set 12 A after all
	got := c.settingsLocked().Steps
	c.mu.Unlock()
	if !slices.Equal(got, []float64{8, 10, 12, 13, 16}) {
		t.Fatalf("steps %v, want [8 10 12 13 16]", got)
	}
	c.save()
	c2 := New(Config{Port: 1, StateFile: file}, nil)
	c2.mu.Lock()
	got2 := c2.settingsLocked().Steps
	c2.mu.Unlock()
	if !slices.Equal(got2, got) {
		t.Fatalf("after reload %v, want %v", got2, got)
	}
}

// The resume method from the config applies until one is learned.
func TestResumeMethodFromConfig(t *testing.T) {
	c := New(Config{Port: 1, ResumeMethod: ResumeRestart}, nil)
	if got := c.Snapshot().ResumeMethod; got != ResumeRestart {
		t.Fatalf("resume method %q, want restart", got)
	}
}

// A session: running energy from the box's register, then the history entry with kWh, minutes and
// card; a StopTransaction replayed after a reconnect is not counted twice; the history survives a
// restart of the bridge (state.json).
func TestSessionHistory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	c := New(Config{Port: 1, StateFile: file}, nil)
	t0 := time.Date(2026, 11, 27, 22, 0, 0, 0, time.UTC)
	start, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "wallbridge",
		MeterStart: 34188, Timestamp: types.NewDateTime(t0)})
	tx := start.TransactionId
	c.mu.Lock()
	c.st.energyWh = 36688 // as from MeterValues
	c.mu.Unlock()
	if got := c.Snapshot().SessionKWh; got != 2.5 {
		t.Fatalf("running session %v kWh, want 2.5", got)
	}
	stop := &core.StopTransactionRequest{TransactionId: tx, MeterStop: 38188, Reason: core.ReasonEVDisconnected,
		IdTag: "wallbridge", Timestamp: types.NewDateTime(t0.Add(90 * time.Minute))}
	c.OnStopTransaction("x", stop)
	c.OnStopTransaction("x", stop) // replayed
	ss := c.Snapshot().Sessions
	if len(ss) != 1 {
		t.Fatalf("%d sessions, want 1", len(ss))
	}
	if s := ss[0]; s.KWh != 4 || s.Minutes != 90 || s.Card != "auto" || s.Reason != "EVDisconnected" || s.Partial {
		t.Fatalf("session %+v, want 4 kWh, 90 min, card auto, EVDisconnected", s)
	}
	if c.Snapshot().SessionKWh != 0 {
		t.Fatal("no session runs any more, session energy must be 0")
	}
	c2 := New(Config{Port: 1, StateFile: file}, nil)
	if ss2 := c2.Snapshot().Sessions; len(ss2) != 1 || ss2[0].KWh != 4 {
		t.Fatalf("after restart %+v, want the one 4 kWh session", ss2)
	}
}

// The history keeps only the newest MaxSessions.
func TestSessionHistoryLimit(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	t0 := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	for i := 0; i < MaxSessions+5; i++ {
		ts := t0.Add(time.Duration(i) * time.Hour)
		r, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "a1b2c3d4",
			MeterStart: i * 1000, Timestamp: types.NewDateTime(ts)})
		c.OnStopTransaction("x", &core.StopTransactionRequest{TransactionId: r.TransactionId, MeterStop: i*1000 + 500,
			IdTag: "a1b2c3d4", Timestamp: types.NewDateTime(ts.Add(30 * time.Minute))})
	}
	ss := c.Snapshot().Sessions
	if len(ss) != MaxSessions || ss[0].Card != "a1b2c3d4" || ss[0].KWh != 0.5 {
		t.Fatalf("%d sessions, newest %+v; want %d, card a1b2c3d4, 0.5 kWh", len(ss), ss[0], MaxSessions)
	}
}

// Sessions from before the history existed are read from the event log once.
func TestImportSessions(t *testing.T) {
	dir := t.TempDir()
	log := `{"accepted":true,"event":"session_start","id_tag":"wallbridge","meter_wh":27190,"time":"2026-11-27T09:15:00+01:00","tx":7}
{"event":"status","time":"2026-11-27T11:06:45+01:00"}
{"by_user":false,"event":"session_stop","id_tag":"wallbridge","meter_wh":34188,"reason":"EVDisconnected","time":"2026-11-27T14:55:00+01:00","tx":7}
{"event":"session_adopted","from":"meter values","status":"Charging","time":"2026-11-28T08:00:00+01:00","tx":8}
{"by_user":true,"event":"session_stop","id_tag":"e5f6a7b8","meter_wh":35000,"reason":"Local","time":"2026-11-28T08:30:00+01:00","tx":8}
`
	if err := os.WriteFile(filepath.Join(dir, "events-2026-11.jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Port: 1}, nil)
	if n := c.ImportSessions(dir); n != 2 {
		t.Fatalf("imported %d, want 2", n)
	}
	ss := c.Snapshot().Sessions
	if ss[0].Tx != 8 || !ss[0].Partial || ss[0].Card != "e5f6a7b8" || ss[0].Minutes != 30 {
		t.Fatalf("newest %+v, want tx 8, partial, card e5f6a7b8, 30 min", ss[0])
	}
	if ss[1].KWh != 6.998 || ss[1].Minutes != 340 || ss[1].Card != "auto" {
		t.Fatalf("older %+v, want 6.998 kWh, 340 min, auto", ss[1])
	}
	if n := c.ImportSessions(dir); n != 0 {
		t.Fatal("a second import must not add anything")
	}
}

func energy(c *Controller, tx int, wh float64, at time.Time) {
	c.OnMeterValues("x", &core.MeterValuesRequest{ConnectorId: 1, TransactionId: &tx, MeterValue: []types.MeterValue{{
		Timestamp: types.NewDateTime(at),
		SampledValue: []types.SampledValue{{Value: fmt.Sprint(wh), Measurand: types.MeasurandEnergyActiveImportRegister,
			Unit: types.UnitOfMeasureWh}},
	}}})
}

// 2026-11-27/28: the box's StartTransaction reached a freshly restarted bridge (answered with id X),
// the box kept its own id 1 and ended the session with StopTransaction 1, then kept tagging its
// MeterValues with X. The bridge held X as running, so the next plug-in got no RemoteStart.
func TestStopUnderBoxOwnID(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	t0 := time.Date(2026, 11, 27, 18, 32, 55, 0, time.UTC)
	start, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "wallbridge",
		MeterStart: 34422, Timestamp: types.NewDateTime(t0)})
	x := start.TransactionId
	c.OnStatusNotification("x", status(core.ChargePointStatusCharging, t0.Add(3*time.Second)))
	energy(c, x, 39404, t0.Add(15*time.Hour))
	c.OnStopTransaction("x", &core.StopTransactionRequest{TransactionId: 1, MeterStop: 39404,
		Reason: core.ReasonEVDisconnected, IdTag: "wallbridge", Timestamp: types.NewDateTime(t0.Add(15*time.Hour + 33*time.Minute))})
	s := c.Snapshot()
	if s.TxID != 0 {
		t.Fatalf("tx %d still running after the box's stop under its own id", s.TxID)
	}
	if h := s.Sessions[0]; h.Tx != x || h.KWh != 4.982 || h.Partial || h.Reason != "EVDisconnected" {
		t.Fatalf("history %+v, want tx %d, 4.982 kWh, complete, EVDisconnected", h, x)
	}
	// the box keeps tagging its reports with X: that must not bring the session back
	c.OnStatusNotification("x", status(core.ChargePointStatusCharging, t0.Add(17*time.Hour)))
	energy(c, x, 39404, t0.Add(17*time.Hour))
	if got := c.Snapshot().TxID; got != 0 {
		t.Fatalf("ended session %d adopted again from a MeterValues tag", got)
	}
}

// A StopTransaction replayed from the box's queue (older than the running session) must not end it.
func TestReplayedOldStopKeepsSession(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	start, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "wallbridge",
		MeterStart: 40000, Timestamp: types.NewDateTime(t0)})
	c.OnStopTransaction("x", &core.StopTransactionRequest{TransactionId: 1, MeterStop: 39404,
		Reason: core.ReasonEVDisconnected, Timestamp: types.NewDateTime(t0.Add(-2 * time.Hour))})
	s := c.Snapshot()
	if s.TxID != start.TransactionId {
		t.Fatalf("tx %d, want the running %d: an old replayed stop ended it", s.TxID, start.TransactionId)
	}
	c.mu.Lock()
	open := c.st.openSess
	c.mu.Unlock()
	if open == nil || open.Tx != start.TransactionId {
		t.Fatalf("open session %+v lost by the replayed stop", open)
	}
}

// A session still held when the box reports a fresh plug-in (Preparing) or an unplug (Available) has
// ended without a stop we could match: drop it so the plug-in gets its RemoteStart. A status stamped
// before the session started is history.
func TestPlugInAndUnplugDropStaleSession(t *testing.T) {
	for _, st := range []core.ChargePointStatus{core.ChargePointStatusPreparing, core.ChargePointStatusAvailable} {
		c := New(Config{Port: 1}, nil)
		t0 := time.Date(2026, 11, 27, 18, 32, 55, 0, time.UTC)
		start, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "wallbridge",
			MeterStart: 34422, Timestamp: types.NewDateTime(t0)})
		c.OnStatusNotification("x", status(st, t0.Add(-time.Minute)))
		if got := c.Snapshot().TxID; got != start.TransactionId {
			t.Fatalf("%s stamped before the session dropped it (tx %d)", st, got)
		}
		energy(c, start.TransactionId, 39404, t0.Add(15*time.Hour))
		c.OnStatusNotification("x", status(st, t0.Add(17*time.Hour)))
		s := c.Snapshot()
		if s.TxID != 0 {
			t.Fatalf("%s: stale session %d still held", st, s.TxID)
		}
		if h := s.Sessions[0]; h.Tx != start.TransactionId || !h.Partial || h.KWh != 4.982 {
			t.Fatalf("%s: history %+v, want tx %d partial 4.982 kWh", st, h, start.TransactionId)
		}
	}
}

// The box rejects stopping a session it doesn't have: the bridge drops it.
func TestRemoteStopRejectedDropsSession(t *testing.T) {
	c := New(Config{Port: 1}, nil)
	start, _ := c.OnStartTransaction("x", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "wallbridge",
		MeterStart: 1000, Timestamp: types.NewDateTime(time.Now().Add(-time.Hour))})
	c.onRemoteStopAnswer(start.TransactionId+1, &core.RemoteStopTransactionConfirmation{Status: types.RemoteStartStopStatusRejected}, nil)
	if c.Snapshot().TxID != start.TransactionId {
		t.Fatal("a rejection for another session dropped the running one")
	}
	c.onRemoteStopAnswer(start.TransactionId, &core.RemoteStopTransactionConfirmation{Status: types.RemoteStartStopStatusAccepted}, nil)
	if c.Snapshot().TxID != start.TransactionId {
		t.Fatal("an accepted stop must wait for the box's StopTransaction")
	}
	c.onRemoteStopAnswer(start.TransactionId, &core.RemoteStopTransactionConfirmation{Status: types.RemoteStartStopStatusRejected}, nil)
	if c.Snapshot().TxID != 0 {
		t.Fatal("rejected stop: the session the box doesn't have is still held")
	}
}
