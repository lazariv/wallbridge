// Package ha links the bridge to Home Assistant over MQTT: entities appear by themselves through
// HA's MQTT discovery, state is published as one JSON document, and commands come back on
// <topic>/set/... . HA is display and convenience only: the bridge works without it, and §14a
// limits cannot be raised from HA (they are applied in package control above any user setting).
package ha

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"

	"github.com/lazariv/wallbridge/internal/box"
	"github.com/lazariv/wallbridge/internal/control"
)

// Bridge is what HA needs from the controller (box.Controller implements it).
type Bridge interface {
	Snapshot() box.Snapshot
	SetMode(control.Mode)
	SetUserMax(float64)
	StartSession()
	StopSession()
	Reset(kind string) (string, error)
	GetConfiguration(keys []string) ([]core.ConfigurationKey, error)
	ChangeConfiguration(key, value string) (string, error)
}

// Extra lets other parts (EEBus) add their own fields to the state document.
type Extra func() map[string]interface{}

// BoxSetting is an OCPP configuration key of the box shown in HA.
type BoxSetting struct {
	Key  string  // OCPP key, e.g. MeterValueSampleInterval
	Name string  // name in HA
	Kind string  // "number" or "switch"
	Min  float64 // number only
	Max  float64
	Unit string
}

// DefaultBoxSettings are harmless to change from HA; nothing here affects §14a.
var DefaultBoxSettings = []BoxSetting{
	{Key: "MeterValueSampleInterval", Name: "Wallbox meter interval", Kind: "number", Min: 5, Max: 60, Unit: "s"},
	{Key: "HeartbeatInterval", Name: "Wallbox heartbeat interval", Kind: "number", Min: 30, Max: 600, Unit: "s"},
	{Key: "LocalAuthorizeOffline", Name: "Cards work while offline", Kind: "switch"},
	{Key: "AllowOfflineTxForUnknownId", Name: "Unknown cards work while offline", Kind: "switch"},
}

type Config struct {
	Broker          string // tcp://homeassistant.local:1883
	Username        string
	Password        string
	ClientID        string
	Topic           string // base topic, "wallbridge"
	DiscoveryPrefix string // "homeassistant"
	DeviceName      string
	Version         string
	Settings        control.Settings
	BoxSettings     []BoxSetting
	Interval        time.Duration // how often to look for changes
	Extra           []ExtraEntity // entities of other parts (EEBus), reading the same state topic
}

// ExtraEntity returns a discovery entry: component (sensor, binary_sensor, ...), id, config.
type ExtraEntity func(stateTopic string) (component, id string, cfg map[string]interface{})

type Link struct {
	cfg    Config
	br     Bridge
	extra  []Extra
	client mqtt.Client

	mu        sync.Mutex
	lastState string
	lastSent  time.Time
	boxCfg    map[string]string
	boxCfgAt  time.Time
	wasConn   bool
	quit      chan struct{}
}

func New(cfg Config, br Bridge, extra ...Extra) *Link {
	if cfg.Topic == "" {
		cfg.Topic = "wallbridge"
	}
	if cfg.DiscoveryPrefix == "" {
		cfg.DiscoveryPrefix = "homeassistant"
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "Wallbox"
	}
	if cfg.ClientID == "" {
		// stable, so the HA device stays the same whichever machine runs the bridge
		cfg.ClientID = "wallbridge"
	}
	if cfg.Interval == 0 {
		cfg.Interval = 2 * time.Second
	}
	if cfg.BoxSettings == nil {
		cfg.BoxSettings = DefaultBoxSettings
	}
	return &Link{cfg: cfg, br: br, extra: extra, boxCfg: map[string]string{}, quit: make(chan struct{})}
}

func (l *Link) t(s string) string { return l.cfg.Topic + "/" + s }

// Run connects (and keeps reconnecting) and publishes until Stop. It blocks.
func (l *Link) Run() {
	o := mqtt.NewClientOptions().AddBroker(l.cfg.Broker).SetClientID(l.cfg.ClientID).
		SetUsername(l.cfg.Username).SetPassword(l.cfg.Password).
		SetAutoReconnect(true).SetConnectRetry(true).SetConnectRetryInterval(10*time.Second).
		SetMaxReconnectInterval(time.Minute).SetKeepAlive(30*time.Second).
		SetWill(l.t("status"), "offline", 1, true).
		SetOnConnectHandler(l.onConnect).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) { slog.Warn("mqtt connection lost", "err", err) })
	l.client = mqtt.NewClient(o)
	l.client.Connect() // retries in the background
	t := time.NewTicker(l.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-l.quit:
			if l.client.IsConnected() {
				l.client.Publish(l.t("status"), 1, true, "offline").WaitTimeout(2 * time.Second)
			}
			l.client.Disconnect(500)
			return
		case <-t.C:
			l.tick()
		}
	}
}

func (l *Link) Stop() { close(l.quit) }

func (l *Link) onConnect(c mqtt.Client) {
	slog.Info("mqtt connected", "broker", l.cfg.Broker)
	c.Publish(l.t("status"), 1, true, "online")
	l.publishDiscovery()
	c.Subscribe(l.t("set/#"), 1, l.onCommand)
	// HA announces a restart with "online": send the discovery again
	c.Subscribe(l.cfg.DiscoveryPrefix+"/status", 1, func(_ mqtt.Client, m mqtt.Message) {
		if string(m.Payload()) == "online" {
			time.AfterFunc(3*time.Second, func() { l.publishDiscovery(); l.publishState(true) })
		}
	})
	l.mu.Lock()
	l.lastState = ""
	l.boxCfgAt = time.Time{}
	l.mu.Unlock()
	l.publishState(true)
}

func (l *Link) tick() {
	if l.client == nil || !l.client.IsConnected() {
		return
	}
	l.publishState(false)
	s := l.br.Snapshot()
	l.mu.Lock()
	refresh := s.Connected && (!l.wasConn || time.Since(l.boxCfgAt) > 10*time.Minute)
	l.wasConn = s.Connected
	l.mu.Unlock()
	if refresh {
		go l.refreshBoxConfig()
	}
}

// state is the JSON document all entities read from.
func (l *Link) state() map[string]interface{} {
	b, _ := json.Marshal(l.br.Snapshot())
	m := map[string]interface{}{}
	_ = json.Unmarshal(b, &m)
	for _, e := range l.extra {
		for k, v := range e() {
			m[k] = v
		}
	}
	return m
}

func (l *Link) publishState(force bool) {
	b, _ := json.Marshal(l.state())
	s := string(b)
	l.mu.Lock()
	changed := s != l.lastState
	due := force || changed || time.Since(l.lastSent) > time.Minute
	if due {
		l.lastState = s
		l.lastSent = time.Now()
	}
	l.mu.Unlock()
	if due {
		l.client.Publish(l.t("state"), 0, true, s)
	}
}

func (l *Link) refreshBoxConfig() {
	keys := make([]string, 0, len(l.cfg.BoxSettings))
	for _, s := range l.cfg.BoxSettings {
		keys = append(keys, s.Key)
	}
	res, err := l.br.GetConfiguration(keys)
	if err != nil {
		slog.Debug("box config", "err", err)
		return
	}
	l.mu.Lock()
	for _, k := range res {
		if k.Value != nil {
			l.boxCfg[k.Key] = *k.Value
		}
	}
	l.boxCfgAt = time.Now()
	b, _ := json.Marshal(l.boxCfg)
	l.mu.Unlock()
	l.client.Publish(l.t("box_config"), 0, true, string(b))
}

// ---------------------------------------------------------------- commands from HA

func (l *Link) onCommand(_ mqtt.Client, m mqtt.Message) {
	what := strings.TrimPrefix(m.Topic(), l.t("set/"))
	val := strings.TrimSpace(string(m.Payload()))
	slog.Info("ha command", "what", what, "value", val)
	switch {
	case what == "mode":
		switch strings.ToLower(val) {
		case "fast":
			l.br.SetMode(control.ModeFast)
		case "off":
			l.br.SetMode(control.ModeOff)
		}
	case what == "max_current":
		a, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return
		}
		if a >= l.cfg.Settings.BoxMaxA {
			a = 0 // the maximum means "no user limit"
		}
		l.br.SetUserMax(a)
	case what == "session":
		switch val {
		case "start":
			l.br.StartSession()
		case "stop":
			l.br.StopSession()
		}
	case what == "reboot":
		go func() { _, _ = l.br.Reset("Soft") }()
	case strings.HasPrefix(what, "box_config/"):
		key := strings.TrimPrefix(what, "box_config/")
		if !l.allowedBoxKey(key) {
			slog.Warn("ha: box setting not allowed", "key", key)
			return
		}
		go func() {
			if st, err := l.br.ChangeConfiguration(key, val); err != nil || st != "Accepted" {
				slog.Warn("ha: box setting", "key", key, "value", val, "status", st, "err", err)
			}
			l.refreshBoxConfig()
		}()
	}
	l.publishState(true)
}

func (l *Link) allowedBoxKey(k string) bool {
	for _, s := range l.cfg.BoxSettings {
		if s.Key == k {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- discovery

type entity struct {
	component string
	id        string
	cfg       map[string]interface{}
}

func (l *Link) device() map[string]interface{} {
	return map[string]interface{}{
		"identifiers":  []string{"wallbridge_" + l.cfg.ClientID},
		"name":         l.cfg.DeviceName,
		"manufacturer": "AXITEC / EN+",
		"model":        "AXIbox 11K (AC011K) via wallbridge",
		"sw_version":   l.cfg.Version,
	}
}

func (l *Link) entities() []entity {
	st := l.t("state")
	set := func(s string) string { return l.t("set/" + s) }
	sensor := func(id, name, tpl string, extra map[string]interface{}) entity {
		c := map[string]interface{}{"name": name, "state_topic": st, "value_template": tpl}
		for k, v := range extra {
			c[k] = v
		}
		return entity{"sensor", id, c}
	}
	bin := func(id, name, cond string, extra map[string]interface{}) entity {
		c := map[string]interface{}{"name": name, "state_topic": st,
			"value_template": "{{ 'ON' if " + cond + " else 'OFF' }}"}
		for k, v := range extra {
			c[k] = v
		}
		return entity{"binary_sensor", id, c}
	}
	diag := map[string]interface{}{"entity_category": "diagnostic"}
	with := func(a map[string]interface{}, b map[string]interface{}) map[string]interface{} {
		m := map[string]interface{}{}
		for k, v := range a {
			m[k] = v
		}
		for k, v := range b {
			m[k] = v
		}
		return m
	}
	amps := map[string]interface{}{"unit_of_measurement": "A", "device_class": "current", "state_class": "measurement"}
	volts := map[string]interface{}{"unit_of_measurement": "V", "device_class": "voltage", "state_class": "measurement", "entity_category": "diagnostic"}

	es := []entity{
		sensor("status", "Status", "{{ value_json.status if value_json.connected else 'offline' }}", map[string]interface{}{"icon": "mdi:ev-station"}),
		sensor("power", "Power", "{{ value_json.power_w if value_json.connected else none }}", map[string]interface{}{"unit_of_measurement": "W", "device_class": "power", "state_class": "measurement"}),
		// unknown until the box has reported its meter: a 0 followed by the real reading would count as consumption
		sensor("energy", "Energy", "{{ (value_json.energy_wh / 1000) | round(3) if value_json.connected and value_json.energy_wh > 0 else none }}", map[string]interface{}{"unit_of_measurement": "kWh", "device_class": "energy", "state_class": "total_increasing"}),
		// the running session's energy, and the history: the newest finished session as the state,
		// all of the last 20 as attributes (for a table on a dashboard)
		sensor("session_energy", "Session energy", "{{ value_json.get('session_kwh', 0) if value_json.transaction_id else 0 }}",
			map[string]interface{}{"unit_of_measurement": "kWh", "device_class": "energy", "icon": "mdi:ev-plug-type2"}),
		sensor("last_session", "Last charging session",
			"{% set s = value_json.get('sessions') or [] %}{{ s[0].kwh if s else none }}",
			map[string]interface{}{"unit_of_measurement": "kWh", "device_class": "energy", "icon": "mdi:history",
				"json_attributes_topic": st,
				"json_attributes_template": "{% set s = value_json.get('sessions') or [] %}" +
					"{{ ({'start': s[0].get('start'), 'end': s[0].get('end'), 'minutes': s[0].minutes, " +
					"'card': s[0].get('card'), 'reason': s[0].get('reason'), 'sessions': s} if s else {}) | tojson }}"}),
		sensor("current_l1", "Current L1", "{{ value_json.currents_a[0] if value_json.connected else none }}", amps),
		sensor("current_l2", "Current L2", "{{ value_json.currents_a[1] if value_json.connected else none }}", amps),
		sensor("current_l3", "Current L3", "{{ value_json.currents_a[2] if value_json.connected else none }}", amps),
		sensor("voltage_l1", "Voltage L1", "{{ value_json.voltages_v[0] if value_json.connected else none }}", volts),
		sensor("voltage_l2", "Voltage L2", "{{ value_json.voltages_v[1] if value_json.connected else none }}", volts),
		sensor("voltage_l3", "Voltage L3", "{{ value_json.voltages_v[2] if value_json.connected else none }}", volts),
		sensor("pilot", "Current offered to car", "{{ value_json.pilot_a if value_json.connected else none }}", amps),
		sensor("allowed", "Allowed current", "{{ value_json.target.current_a }}", amps),
		sensor("allowed_reason", "Allowed current reason", "{{ value_json.target.reason }}", diag),
		sensor("car_state", "Car", "{% set m = {'A': 'not connected', 'B': 'connected', 'C': 'charging', 'D': 'charging (vent)'} %}{{ m.get(value_json.car_state, value_json.car_state or 'unknown') }}", map[string]interface{}{"icon": "mdi:car-electric"}),
		sensor("phases", "Phases in use", "{{ value_json.phases if value_json.phases > 0 else 'unknown' }}", map[string]interface{}{"icon": "mdi:sine-wave"}),
		sensor("grid_limit_w", "§14a limit", "{{ value_json.grid_limit.w if value_json.grid_limit.active else 'none' }}", map[string]interface{}{"icon": "mdi:transmission-tower"}),
		sensor("grid_limit_source", "§14a limit source", "{{ value_json.grid_limit.get('source') or 'none' }}", diag),
		sensor("problem", "Problem", "{{ value_json.get('problem') or 'none' }}", map[string]interface{}{"icon": "mdi:alert-circle-outline"}),
		sensor("rssi", "Wallbox WiFi signal", "{{ (value_json.rssi if value_json.rssi != 0 else none) if value_json.connected else none }}", with(diag, map[string]interface{}{"unit_of_measurement": "dBm", "device_class": "signal_strength", "state_class": "measurement"})),
		sensor("temperature", "Wallbox temperature", "{{ (value_json.temp_c if value_json.temp_c != 0 else none) if value_json.connected else none }}", with(diag, map[string]interface{}{"unit_of_measurement": "°C", "device_class": "temperature", "state_class": "measurement"})),
		sensor("resume_method", "Resume method", "{{ value_json.get('resume_method') or 'not learned yet' }}", diag),
		sensor("transaction", "Session", "{{ value_json.transaction_id if value_json.transaction_id else 'none' }}", diag),
		bin("connected", "Wallbox connected", "value_json.connected", map[string]interface{}{"device_class": "connectivity", "entity_category": "diagnostic"}),
		bin("grid_limited", "§14a limit active", "value_json.grid_limit.active", map[string]interface{}{"icon": "mdi:transmission-tower-export"}),
		bin("verified", "Limit confirmed by wallbox", "value_json.verified", diag),
		bin("user_stopped", "Stopped by card or user", "value_json.user_stopped", nil),
		{"select", "mode", map[string]interface{}{"name": "Mode", "state_topic": st, "value_template": "{{ value_json.mode }}",
			"command_topic": set("mode"), "options": []string{"fast", "off"}, "icon": "mdi:ev-plug-type2"}},
		{"number", "max_current", map[string]interface{}{"name": "Maximum current", "state_topic": st,
			"value_template": fmt.Sprintf("{{ value_json.user_max_a if value_json.user_max_a > 0 else %g }}", l.cfg.Settings.BoxMaxA),
			"command_topic":  set("max_current"), "min": l.cfg.Settings.BoxMinA, "max": l.cfg.Settings.BoxMaxA, "step": 1,
			"unit_of_measurement": "A", "mode": "slider", "icon": "mdi:current-ac"}},
		{"button", "start", map[string]interface{}{"name": "Start charging", "command_topic": set("session"), "payload_press": "start", "icon": "mdi:play"}},
		{"button", "stop", map[string]interface{}{"name": "Stop charging", "command_topic": set("session"), "payload_press": "stop", "icon": "mdi:stop"}},
		{"button", "reboot", map[string]interface{}{"name": "Reboot wallbox", "command_topic": set("reboot"), "payload_press": "soft",
			"device_class": "restart", "entity_category": "config"}},
	}
	for _, b := range l.cfg.BoxSettings {
		id := "box_" + strings.ToLower(b.Key)
		c := map[string]interface{}{"name": b.Name, "state_topic": l.t("box_config"),
			"value_template": "{{ value_json." + b.Key + " }}", "command_topic": set("box_config/" + b.Key),
			"entity_category": "config"}
		switch b.Kind {
		case "switch":
			c["payload_on"], c["payload_off"], c["state_on"], c["state_off"] = "true", "false", "true", "false"
			es = append(es, entity{"switch", id, c})
		default:
			c["min"], c["max"], c["step"], c["mode"] = b.Min, b.Max, 1, "box"
			if b.Unit != "" {
				c["unit_of_measurement"] = b.Unit
			}
			es = append(es, entity{"number", id, c})
		}
	}
	return es
}

func (l *Link) publishDiscovery() {
	dev := l.device()
	base := "wallbridge_" + strings.ReplaceAll(l.cfg.ClientID, "-", "_")
	all := l.entities()
	for _, f := range l.cfg.Extra {
		c, id, cfg := f(l.t("state"))
		all = append(all, entity{c, id, cfg})
	}
	for _, e := range all {
		e.cfg["unique_id"] = base + "_" + e.id
		e.cfg["default_entity_id"] = e.component + ".wallbox_" + e.id // replaces the deprecated object_id
		e.cfg["device"] = dev
		e.cfg["availability_topic"] = l.t("status")
		e.cfg["origin"] = map[string]interface{}{"name": "wallbridge", "sw_version": l.cfg.Version}
		b, _ := json.Marshal(e.cfg)
		topic := fmt.Sprintf("%s/%s/%s/%s/config", l.cfg.DiscoveryPrefix, e.component, base, e.id)
		l.client.Publish(topic, 1, true, b)
	}
}
