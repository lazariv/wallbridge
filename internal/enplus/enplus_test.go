package enplus

import "testing"

// Real payloads from the box's log of 2026-11-08/10.
func TestParseRealReports(t *testing.T) {
	p, err := ParseChargingParams(`{"duty":133,"cpVolt":637,"transactionId":1794338266,"totalPowerFactor":0,"aPhasesPowerFactor":0,"bPhasesPowerFactor":100,"cPhasesPowerFactor":0,"ccVolt":0,"offset0":1997,"offset1":2006,"leakcurr":0,"AMBTemp":312,"lockStatus":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if p.PilotA != 8 || p.CarState != "C" || p.TransactionID != 1794338266 || p.AmbTempC != 31.2 {
		t.Fatalf("%+v", p)
	}
	e, err := ParseEsp32Info(`{"nodetype":"root","rssi":-49,"fatfs_status":0}`)
	if err != nil || e.RSSI != -49 {
		t.Fatalf("%+v %v", e, err)
	}
}

func TestPilot(t *testing.T) {
	for duty, want := range map[int]float64{0: 0, 50: 0, 1000: 0, 100: 6, 133: 8, 150: 9, 266: 16, 900: 65} {
		if got := PilotAmps(duty); got != want {
			t.Errorf("duty %d: got %g want %g", duty, got, want)
		}
	}
	for _, a := range []float64{6, 8, 9, 10, 13, 16} {
		if got := PilotAmps(DutyFor(a)); got != a {
			t.Errorf("%g A -> duty %d -> %g A", a, DutyFor(a), got)
		}
	}
	for v, want := range map[int]string{1240: "A", 940: "B", 934: "B", 640: "C", 300: "D", 0: "E/F"} {
		if got := CarState(v); got != want {
			t.Errorf("cpVolt %d: got %s want %s", v, got, want)
		}
	}
}
