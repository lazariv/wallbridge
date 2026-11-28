package box

import (
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/firmware"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/types"
)

var errTimeout = errors.New("the box did not answer in time")

// statusOf returns the Status field of an OCPP confirmation, or the error text.
func statusOf(conf interface{}, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	v := reflect.ValueOf(conf)
	if !v.IsValid() || (v.Kind() == reflect.Ptr && v.IsNil()) {
		return "no answer"
	}
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if f := v.FieldByName("Status"); f.IsValid() {
		return f.String()
	}
	return "ok"
}

func parseFloat(s string) (float64, error) { return strconv.ParseFloat(strings.TrimSpace(s), 64) }

func phaseIndex(p types.Phase) int {
	switch p {
	case types.PhaseL1, types.PhaseL1N:
		return 0
	case types.PhaseL2, types.PhaseL2N:
		return 1
	case types.PhaseL3, types.PhaseL3N:
		return 2
	}
	return -1
}

func equalFold(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func round1(x float64) float64 { return float64(int(x*10+0.5)) / 10 }

// fwHandler answers the firmware/diagnostics notifications the box might send.
type fwHandler struct{}

func (fwHandler) OnDiagnosticsStatusNotification(string, *firmware.DiagnosticsStatusNotificationRequest) (*firmware.DiagnosticsStatusNotificationConfirmation, error) {
	return firmware.NewDiagnosticsStatusNotificationConfirmation(), nil
}

func (fwHandler) OnFirmwareStatusNotification(string, *firmware.FirmwareStatusNotificationRequest) (*firmware.FirmwareStatusNotificationConfirmation, error) {
	return firmware.NewFirmwareStatusNotificationConfirmation(), nil
}
