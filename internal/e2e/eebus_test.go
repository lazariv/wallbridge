package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"sync"
	"testing"
	"time"

	eebusapi "github.com/enbility/eebus-go/api"
	"github.com/enbility/eebus-go/service"
	ucapi "github.com/enbility/eebus-go/usecases/api"
	eglpc "github.com/enbility/eebus-go/usecases/eg/lpc"
	shipapi "github.com/enbility/ship-go/api"
	"github.com/enbility/ship-go/cert"
	"github.com/enbility/ship-go/mdns"
	spineapi "github.com/enbility/spine-go/api"
	"github.com/enbility/spine-go/model"

	"github.com/lazariv/wallbridge/internal/control"
	"github.com/lazariv/wallbridge/internal/eebus"
	"github.com/lazariv/wallbridge/internal/eventlog"
)

// steuerbox simulates the grid operator's control box: an EEBus Energy Guard with LPC.
type steuerbox struct {
	svc       *service.Service
	lpc       ucapi.EgLPCInterface
	ski       string
	mu        sync.Mutex
	entity    spineapi.EntityRemoteInterface
	connected bool
}

func newSteuerbox(t *testing.T, port int, trust string, net *memNet) *steuerbox {
	t.Helper()
	c, err := cert.CreateCertificate("Test", "Test", "DE", "Steuerbox-Test")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := eebusapi.NewConfiguration("Test", "Test", "ControlBox", "SB-0001",
		[]shipapi.DeviceCategoryType{shipapi.DeviceCategoryTypeGridConnectionHub},
		model.DeviceTypeTypeElectricitySupplySystem, []model.EntityTypeType{model.EntityTypeTypeGridGuard},
		port, c, time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	conf.SetAlternateIdentifier("Test-ControlBox-0001")
	conf.SetMdnsProviderSelection(mdns.MdnsProviderSelectionTestSetup)
	sb := &steuerbox{}
	sb.svc = service.NewService(conf, sb)
	sb.svc.SetLogging(nopLog{})
	if err := sb.svc.Setup(); err != nil {
		t.Fatal(err)
	}
	injectMdns(t, sb.svc, net.provider())
	ent := sb.svc.LocalDevice().EntityForType(model.EntityTypeTypeGridGuard)
	sb.lpc = eglpc.NewLPC(ent, sb.onEvent)
	if err := sb.svc.AddUseCase(sb.lpc); err != nil {
		t.Fatal(err)
	}
	sb.ski = sb.svc.LocalService().SKI()
	sb.svc.RegisterRemoteService(shipapi.NewServiceIdentity(trust, "", ""))
	if err := sb.svc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() { sb.svc.Shutdown(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return sb
}

func (s *steuerbox) onEvent(_ string, _ spineapi.DeviceRemoteInterface, e spineapi.EntityRemoteInterface, ev eebusapi.EventType) {
	if ev == eglpc.UseCaseSupportUpdate {
		s.mu.Lock()
		s.entity = e
		s.mu.Unlock()
	}
}

func (s *steuerbox) target() spineapi.EntityRemoteInterface {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entity
}

func (s *steuerbox) write(t *testing.T, l ucapi.LoadLimit) {
	t.Helper()
	ok := make(chan bool, 1)
	if _, err := s.lpc.WriteConsumptionLimit(s.target(), l, func(r model.ResultDataType, _ model.MsgCounterType) {
		ok <- r.ErrorNumber != nil && *r.ErrorNumber == model.ErrorNumberTypeNoError
	}); err != nil {
		t.Fatal("write limit:", err)
	}
	select {
	case accepted := <-ok:
		if !accepted {
			t.Fatal("the bridge refused the limit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer to the limit write")
	}
}

func (s *steuerbox) RemoteServiceConnected(eebusapi.ServiceInterface, shipapi.ServiceIdentity) {
	s.mu.Lock()
	s.connected = true
	s.mu.Unlock()
}
func (s *steuerbox) RemoteServiceDisconnected(eebusapi.ServiceInterface, shipapi.ServiceIdentity) {
	s.mu.Lock()
	s.connected = false
	s.mu.Unlock()
}
func (s *steuerbox) VisibleRemoteMdnsServicesUpdated(eebusapi.ServiceInterface, []shipapi.RemoteMdnsService) {
}
func (s *steuerbox) ServiceUpdated(shipapi.ServiceIdentity) {}
func (s *steuerbox) ServicePairingDetailUpdate(shipapi.ServiceIdentity, *shipapi.ConnectionStateDetail) {
}
func (s *steuerbox) ServiceAutoTrusted(eebusapi.ServiceInterface, shipapi.ServiceIdentity) {}
func (s *steuerbox) ServiceAutoTrustFailed(eebusapi.ServiceInterface, shipapi.ServiceIdentity, error) {
}
func (s *steuerbox) ServiceAutoTrustRemoved(eebusapi.ServiceInterface, shipapi.ServiceIdentity, string) {
}
func (s *steuerbox) AllowWaitingForTrust(shipapi.ServiceIdentity) bool { return true }

type nopLog struct{}

func (nopLog) Trace(...interface{})          {}
func (nopLog) Tracef(string, ...interface{}) {}
func (nopLog) Debug(...interface{})          {}
func (nopLog) Debugf(string, ...interface{}) {}
func (nopLog) Info(...interface{})           {}
func (nopLog) Infof(string, ...interface{})  {}
func (nopLog) Error(...interface{})          {}
func (nopLog) Errorf(string, ...interface{}) {}

// The whole §14a chain: Steuerbox -> EEBus -> bridge -> OCPP -> wallbox -> car.
func TestSteuerbox(t *testing.T) {
	c, sim := setup(t, fastQuirks("txprofile"), control.DefaultSettings())
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "charging, 2 phases", func() bool { return charging(sim, 16)() && c.Snapshot().Phases == 2 })

	// the bridge's EEBus side, with a throw-away certificate and short LPC timers
	bc, err := cert.CreateCertificate("Test", "Test", "DE", "Bridge-Test")
	if err != nil {
		t.Fatal(err)
	}
	sbPort, brPort := freePort(t), freePort(t)
	log, _ := eventlog.New(t.TempDir())
	// we need the Steuerbox's SKI before it exists: create the bridge after it, trusting it
	var br *eebus.EEBus
	sbReady := make(chan *steuerbox, 1)
	brSKI := mustSKI(t, bc)
	mnet := &memNet{}
	go func() { sbReady <- newSteuerbox(t, sbPort, brSKI, mnet) }()
	sb := <-sbReady
	br, err = eebus.New(eebus.Config{Port: brPort, Certificate: &bc, SteuerboxSKI: sb.ski, ShipID: "WALLBRIDGE-TEST", MdnsSelection: mdns.MdnsProviderSelectionTestSetup,
		HeartbeatTimeout: 3 * time.Second, ReleaseTimeout: 3 * time.Second, Tick: 100 * time.Millisecond}, log, c.SetGridLimit)
	if err != nil {
		t.Fatal(err)
	}
	if br.SKI() != brSKI {
		t.Fatalf("SKI %s != %s", br.SKI(), brSKI)
	}
	injectMdns(t, br.Service(), mnet.provider())
	if err := br.Start(); err != nil {
		t.Fatal(err)
	}
	go br.Run()
	t.Cleanup(br.Stop)

	// 1. no heartbeat yet: failsafe 4.2 kW -> 9 A on 2 phases
	eventually(t, 3*time.Second, "failsafe at start: 8 A (box step)", charging(sim, 8))
	if st := br.Status(); st.State != eebus.StateFailsafe {
		t.Fatalf("state %s", st.State)
	}

	// 2. the Steuerbox connects (mDNS + SHIP + SPINE) and starts its heartbeat
	eventually(t, 45*time.Second, "Steuerbox found the bridge", func() bool { return sb.target() != nil })
	sb.lpc.StartHeartbeat()
	eventually(t, 15*time.Second, "heartbeat back, no limit: 16 A", charging(sim, 16))
	t.Logf("after heartbeat: %+v", br.Status())

	// 3. a limit of 6 kW -> 13 A on 2 phases (6000 / 460 = 13.04)
	sb.write(t, ucapi.LoadLimit{Value: 6000, IsActive: true})
	eventually(t, 5*time.Second, "6 kW limit: 13 A", charging(sim, 13))

	// 4. released
	sb.write(t, ucapi.LoadLimit{Value: 6000, IsActive: false})
	eventually(t, 5*time.Second, "released: 16 A", charging(sim, 16))

	// 5. a limit with a duration ends by itself
	sb.write(t, ucapi.LoadLimit{Value: 5000, IsActive: true, Duration: 3 * time.Second})
	eventually(t, 5*time.Second, "5 kW: 10 A", charging(sim, 10))
	eventually(t, 8*time.Second, "duration over: 16 A", charging(sim, 16))

	// 6. the Steuerbox sets the failsafe limit to 5 kW and then goes silent
	if _, err := sb.lpc.WriteFailsafeConsumptionActivePowerLimit(sb.target(), 5000); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "failsafe value received", func() bool { return br.Status().FailsafeLimitW == 5000 })
	sb.lpc.StopHeartbeat()
	eventually(t, 10*time.Second, "heartbeat lost: failsafe 5 kW = 10 A", charging(sim, 10))
	if st := br.Status(); st.State != eebus.StateFailsafe {
		t.Fatalf("state %s", st.State)
	}

	// 7. heartbeat back plus a new limit: failsafe ends at once (LPC-916)
	sb.lpc.StartHeartbeat()
	time.Sleep(1500 * time.Millisecond)
	sb.write(t, ucapi.LoadLimit{Value: 7000, IsActive: true, DeleteDuration: true}) // clears step 5's end time
	eventually(t, 5*time.Second, "new limit after failsafe: 13 A (box step below 15)", charging(sim, 13))
	if p := sim.State().PowerW; p > 7000 {
		t.Fatalf("power %.0f W above the 7 kW limit", p)
	}
	t.Logf("final: %+v", br.Status())
}

func mustSKI(t *testing.T, c tls.Certificate) string {
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	ski, err := cert.SkiFromCertificate(leaf)
	if err != nil {
		t.Fatal(err)
	}
	return ski
}
