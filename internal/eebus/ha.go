package eebus

import "github.com/lazariv/wallbridge/internal/ha"

// HAState adds the EEBus status to the Home Assistant state document under "eebus".
func (e *EEBus) HAState() map[string]interface{} {
	return map[string]interface{}{"eebus": e.Status()}
}

// HAEntities are the Steuerbox entities in Home Assistant.
func HAEntities() []ha.ExtraEntity {
	sensor := func(id, name, tpl string, extra map[string]interface{}) ha.ExtraEntity {
		return func(st string) (string, string, map[string]interface{}) {
			c := map[string]interface{}{"name": name, "state_topic": st, "value_template": tpl}
			for k, v := range extra {
				c[k] = v
			}
			return "sensor", id, c
		}
	}
	diag := map[string]interface{}{"entity_category": "diagnostic"}
	return []ha.ExtraEntity{
		func(st string) (string, string, map[string]interface{}) {
			return "binary_sensor", "steuerbox_connected", map[string]interface{}{"name": "Steuerbox connected",
				"state_topic": st, "value_template": "{{ 'ON' if value_json.eebus.connected else 'OFF' }}",
				"device_class": "connectivity"}
		},
		sensor("lpc_state", "§14a state", "{{ value_json.eebus.state }}", map[string]interface{}{"icon": "mdi:transmission-tower"}),
		sensor("lpc_heartbeat_age", "Steuerbox heartbeat age", "{{ value_json.eebus.heartbeat_age_s if value_json.eebus.heartbeat_age_s >= 0 else 'never' }}",
			map[string]interface{}{"unit_of_measurement": "s", "entity_category": "diagnostic"}),
		sensor("lpc_limit", "Steuerbox limit", "{{ value_json.eebus.limit_w if value_json.eebus.limit_active else 'none' }}",
			map[string]interface{}{"icon": "mdi:transmission-tower-import"}),
		sensor("lpc_failsafe_limit", "Failsafe limit", "{{ value_json.eebus.failsafe_limit_w }}",
			map[string]interface{}{"unit_of_measurement": "W", "device_class": "power", "entity_category": "diagnostic"}),
		sensor("eebus_ski", "EEBus SKI", "{{ value_json.eebus.ski }}", diag),
	}
}
