// Package enplus decodes the vendor reports the EN+ AC011K (AXITEC AXIbox) sends as OCPP
// DataTransfer with vendorId "EN+". Formats as seen in the box's logs (2026-11-08/10):
//
//	cpChargingParameterRpt (every 10 s):
//	  {"duty":266,"cpVolt":640,"transactionId":1794338266,"AMBTemp":288,"lockStatus":1,...}
//	cpEsp32InfoRpt (on every (re)connect):
//	  {"nodetype":"root","rssi":-49,"fatfs_status":0}
//
// "data" is a JSON string that contains JSON.
package enplus

import (
	"encoding/json"
	"fmt"
)

const (
	VendorID          = "EN+"
	MsgChargingParams = "cpChargingParameterRpt"
	MsgEsp32Info      = "cpEsp32InfoRpt"
)

// ChargingParams is the box's own view of the control pilot and the car.
type ChargingParams struct {
	Duty          int     // control pilot PWM in 0.1 %
	CpVoltX100    int     // pilot voltage in 10 mV (940 = 9.4 V)
	TransactionID int     // 0 = no OCPP transaction (charging outside OCPP, or none)
	AmbTempC      float64 // box temperature
	PilotA        float64 // current offered to the car, from Duty
	CarState      string  // A (no car), B (connected), C (charging), D, E/F
}

// Esp32Info carries the box's WiFi signal.
type Esp32Info struct {
	NodeType string
	RSSI     int
}

type rawParams struct {
	Duty          int `json:"duty"`
	CpVolt        int `json:"cpVolt"`
	TransactionID int `json:"transactionId"`
	AMBTemp       int `json:"AMBTemp"`
}

type rawEsp32 struct {
	NodeType string `json:"nodetype"`
	RSSI     int    `json:"rssi"`
}

// decodeData accepts "data" as a JSON string (what the box sends) or as an object.
func decodeData(data interface{}, v interface{}) error {
	switch d := data.(type) {
	case string:
		return json.Unmarshal([]byte(d), v)
	case nil:
		return fmt.Errorf("no data")
	default:
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, v)
	}
}

// ParseChargingParams decodes a cpChargingParameterRpt payload.
func ParseChargingParams(data interface{}) (ChargingParams, error) {
	var r rawParams
	if err := decodeData(data, &r); err != nil {
		return ChargingParams{}, err
	}
	return ChargingParams{
		Duty:          r.Duty,
		CpVoltX100:    r.CpVolt,
		TransactionID: r.TransactionID,
		AmbTempC:      float64(r.AMBTemp) / 10,
		PilotA:        PilotAmps(r.Duty),
		CarState:      CarState(r.CpVolt),
	}, nil
}

// ParseEsp32Info decodes a cpEsp32InfoRpt payload.
func ParseEsp32Info(data interface{}) (Esp32Info, error) {
	var r rawEsp32
	if err := decodeData(data, &r); err != nil {
		return Esp32Info{}, err
	}
	return Esp32Info{NodeType: r.NodeType, RSSI: r.RSSI}, nil
}

// PilotAmps converts the duty (0.1 %) into the current offered, IEC 61851-1:
// 10–85 %: % × 0.6 A; 85–96 %: (% − 64) × 2.5 A; 8–10 %: 6 A; 0, 5 % or 100 %: nothing.
func PilotAmps(duty int) float64 {
	pct := float64(duty) / 10
	switch {
	case pct < 8 || pct > 96.5:
		return 0
	case pct < 10:
		return 6
	case pct <= 85:
		return round1(pct * 0.6)
	default:
		return round1((pct - 64) * 2.5)
	}
}

// DutyFor is the duty (0.1 %) the box uses for a current (inverse of PilotAmps for 6–51 A).
func DutyFor(amps float64) int {
	if amps <= 0 {
		return 0
	}
	return int(amps/0.6*10 + 0.5)
}

// CarState maps the pilot voltage (10 mV) to the IEC 61851 state.
func CarState(cpVoltX100 int) string {
	v := float64(cpVoltX100) / 100
	switch {
	case v >= 10.5:
		return "A"
	case v >= 7.5:
		return "B"
	case v >= 4.5:
		return "C"
	case v >= 1.5:
		return "D"
	default:
		return "E/F"
	}
}

// MarshalData builds the "data" string the way the box sends it (for the simulator).
func MarshalData(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func round1(x float64) float64 { return float64(int(x*10+0.5)) / 10 }
