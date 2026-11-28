// wallbridge: §14a bridge for the AXITEC AXIbox 11K (EN+ AC011K). An OCPP 1.6J central system for the
// box, an EEBus LPC controllable system for the Steuerbox, Home Assistant over MQTT, a local HTTP API.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocppj"
	"gopkg.in/yaml.v3"

	"github.com/lazariv/wallbridge/internal/box"
	"github.com/lazariv/wallbridge/internal/control"
	"github.com/lazariv/wallbridge/internal/eebus"
	"github.com/lazariv/wallbridge/internal/eventlog"
	"github.com/lazariv/wallbridge/internal/ha"
)

var version = "dev"

type Config struct {
	OCPP struct {
		Port        int      `yaml:"port"`
		StationID   string   `yaml:"station_id"`
		IdTag       string   `yaml:"id_tag"`
		AllowedTags []string `yaml:"allowed_tags"`
		Trace       bool     `yaml:"trace"` // log every OCPP message (for box tests)
	} `yaml:"ocpp"`
	Box struct {
		MinCurrent   float64   `yaml:"min_current"`
		MaxCurrent   float64   `yaml:"max_current"`
		Voltage      float64   `yaml:"voltage"`
		AssumePhases int       `yaml:"assume_phases"`
		CurrentSteps []float64 `yaml:"current_steps"` // currents the box can set ([] = any whole amp)
		ResumeMethod string    `yaml:"resume_method"` // how this box resumes after a pause ("" = find out)
	} `yaml:"box"`
	StartMode string `yaml:"start_mode"`
	DataDir   string `yaml:"data_dir"`
	HTTP      struct {
		Listen  string `yaml:"listen"`
		TestAPI bool   `yaml:"test_api"` // enables /api/test/gridlimit (simulated §14a signal)
	} `yaml:"http"`
	MQTT struct {
		Broker       string `yaml:"broker"` // tcp://homeassistant.local:1883 (empty = no Home Assistant link)
		Username     string `yaml:"username"`
		Password     string `yaml:"password"`
		PasswordFile string `yaml:"password_file"`
		Topic        string `yaml:"topic"`
		ClientID     string `yaml:"client_id"` // also the HA device identity (default "wallbridge")
		DeviceName   string `yaml:"device_name"`
	} `yaml:"mqtt"`
	EEBus struct {
		Enabled          bool          `yaml:"enabled"` // true from the Steuerbox commissioning on
		Port             int           `yaml:"port"`
		CertFile         string        `yaml:"cert_file"`
		KeyFile          string        `yaml:"key_file"`
		ShipID           string        `yaml:"ship_id"`
		SteuerboxSKI     string        `yaml:"steuerbox_ski"`
		Interfaces       []string      `yaml:"interfaces"`
		FailsafeLimit    float64       `yaml:"failsafe_limit"`
		FailsafeDuration time.Duration `yaml:"failsafe_duration"`
		NominalMax       float64       `yaml:"nominal_max"`
	} `yaml:"eebus"`
	LogLevel string `yaml:"log_level"`
}

func loadConfig(path string) (Config, error) {
	var c Config
	c.OCPP.Port = 8887
	c.Box.MinCurrent, c.Box.MaxCurrent, c.Box.Voltage, c.Box.AssumePhases = 8, 16, 230, 3
	c.Box.CurrentSteps = append([]float64(nil), control.AXIboxSteps...)
	c.StartMode = "fast"
	c.DataDir = "/var/lib/wallbridge"
	c.HTTP.Listen = "127.0.0.1:7071"
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, err
		}
		if err := yaml.Unmarshal(b, &c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	return c, nil
}

func main() {
	cfgPath := flag.String("config", "/etc/wallbridge/config.yaml", "config file")
	showVersion := flag.Bool("version", false, "print the version")
	newIdentity := flag.String("eebus-new-identity", "", "create an EEBus certificate and key in this folder, print the SKI, exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *newIdentity != "" {
		ski, err := eebus.CreateIdentity(*newIdentity)
		if err != nil {
			fmt.Fprintln(os.Stderr, "eebus identity:", err)
			os.Exit(1)
		}
		fmt.Printf("created %s/eebus-cert.pem and eebus-key.pem\nSKI %s\n", *newIdentity, ski)
		return
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	level := slog.LevelInfo
	if cfg.LogLevel == "debug" {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	if cfg.OCPP.Trace {
		ocppj.SetLogger(frameLogger{})
	}

	events, err := eventlog.New(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "data dir:", err)
		os.Exit(2)
	}
	switch cfg.Box.ResumeMethod {
	case "", box.ResumeResend, box.ResumeTxProfile, box.ResumeAvailability, box.ResumeRestart:
	default:
		fmt.Fprintln(os.Stderr, "config: box.resume_method must be resend, txprofile, availability or restart")
		os.Exit(2)
	}
	if len(cfg.OCPP.AllowedTags) == 0 {
		slog.Warn("allowed_tags is empty: every RFID card can start and stop sessions")
	}
	events.Event("start", "version", version, "station", cfg.OCPP.StationID)

	settings := control.Settings{VoltageV: cfg.Box.Voltage, BoxMinA: cfg.Box.MinCurrent, BoxMaxA: cfg.Box.MaxCurrent,
		AssumePhases: cfg.Box.AssumePhases, Steps: cfg.Box.CurrentSteps}
	ctl := box.New(box.Config{
		Port: cfg.OCPP.Port, StationID: cfg.OCPP.StationID, IdTag: cfg.OCPP.IdTag, AllowedTags: cfg.OCPP.AllowedTags,
		Settings:     settings,
		Mode:         control.Mode(cfg.StartMode),
		StateFile:    filepath.Join(cfg.DataDir, "state.json"),
		ResumeMethod: cfg.Box.ResumeMethod,
	}, events)
	if n := ctl.ImportSessions(cfg.DataDir); n > 0 {
		slog.Info("charging sessions imported from the event log", "n", n)
	}

	go ctl.Run()

	var eb *eebus.EEBus
	if cfg.EEBus.Enabled {
		eb, err = eebus.New(eebus.Config{Port: cfg.EEBus.Port, CertFile: cfg.EEBus.CertFile, KeyFile: cfg.EEBus.KeyFile,
			ShipID: cfg.EEBus.ShipID, SteuerboxSKI: cfg.EEBus.SteuerboxSKI, Interfaces: cfg.EEBus.Interfaces,
			FailsafeLimitW: cfg.EEBus.FailsafeLimit, FailsafeDuration: cfg.EEBus.FailsafeDuration,
			NominalMaxW: cfg.EEBus.NominalMax}, events, ctl.SetGridLimit)
		if err != nil {
			fmt.Fprintln(os.Stderr, "eebus:", err)
			os.Exit(2)
		}
		if cfg.EEBus.SteuerboxSKI == "" {
			slog.Warn("eebus: no steuerbox_ski: no Steuerbox will be trusted, the failsafe limit stays on")
		}
		if err := eb.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "eebus start:", err)
			os.Exit(2)
		}
		go eb.Run()
		slog.Info("eebus running", "ski", eb.SKI(), "steuerbox", cfg.EEBus.SteuerboxSKI)
	}

	var link *ha.Link
	if cfg.MQTT.Broker != "" {
		pw := cfg.MQTT.Password
		if cfg.MQTT.PasswordFile != "" {
			b, err := os.ReadFile(cfg.MQTT.PasswordFile)
			if err != nil {
				fmt.Fprintln(os.Stderr, "mqtt password file:", err)
				os.Exit(2)
			}
			pw = strings.TrimSpace(string(b))
		}
		hc := ha.Config{Broker: cfg.MQTT.Broker, Username: cfg.MQTT.Username, Password: pw,
			Topic: cfg.MQTT.Topic, ClientID: cfg.MQTT.ClientID, DeviceName: cfg.MQTT.DeviceName, Version: version, Settings: settings}
		var extra []ha.Extra
		if eb != nil {
			hc.Extra = eebus.HAEntities()
			extra = append(extra, eb.HAState)
		}
		link = ha.New(hc, ctl, extra...)
		go link.Run()
	}

	if cfg.HTTP.Listen != "" {
		go serveHTTP(cfg.HTTP.Listen, cfg.HTTP.TestAPI, ctl, eb)
	}
	slog.Info("wallbridge running", "version", version, "ocpp_port", cfg.OCPP.Port, "http", cfg.HTTP.Listen)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	events.Event("stop")
	if link != nil {
		link.Stop()
	}
	if eb != nil {
		eb.Stop()
		time.Sleep(time.Second) // let EEBus close its connection
	}
	ctl.Stop()
}

// frameLogger passes ocpp-go's raw OCPP-J messages to the log (ocpp.trace): one line per message,
// dir=send|recv, frame=the JSON array. ocpp-go's other debug lines are dropped; its errors are kept.
type frameLogger struct{}

func (frameLogger) Debugf(format string, args ...interface{}) {
	if !strings.Contains(format, "JSON message") || len(args) == 0 {
		return
	}
	dir := "recv"
	if strings.HasPrefix(format, "sent") {
		dir = "send"
	}
	slog.Info("ocpp", "dir", dir, "frame", fmt.Sprint(args[len(args)-1]))
}
func (frameLogger) Debug(...interface{})         {}
func (frameLogger) Info(...interface{})          {}
func (frameLogger) Infof(string, ...interface{}) {}
func (frameLogger) Error(args ...interface{})    { slog.Warn("ocpp-j", "err", fmt.Sprint(args...)) }
func (l frameLogger) Errorf(f string, a ...interface{}) {
	slog.Warn("ocpp-j", "err", fmt.Sprintf(f, a...))
}

// ---------------------------------------------------------------- local HTTP API

func serveHTTP(addr string, testAPI bool, c *box.Controller, eb *eebus.EEBus) {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v interface{}, err error) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
	}
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { reply(w, c.Snapshot(), nil) })
	mux.HandleFunc("GET /api/eebus", func(w http.ResponseWriter, r *http.Request) {
		if eb == nil {
			reply(w, nil, fmt.Errorf("eebus is not enabled"))
			return
		}
		reply(w, eb.Status(), nil)
	})
	mux.HandleFunc("POST /api/mode/{mode}", func(w http.ResponseWriter, r *http.Request) {
		m := control.Mode(r.PathValue("mode"))
		if m != control.ModeFast && m != control.ModeOff {
			reply(w, nil, fmt.Errorf("mode must be fast or off"))
			return
		}
		c.SetMode(m)
		reply(w, c.Snapshot(), nil)
	})
	mux.HandleFunc("POST /api/maxcurrent/{a}", func(w http.ResponseWriter, r *http.Request) {
		a, err := strconv.ParseFloat(r.PathValue("a"), 64)
		if err != nil || a < 0 || a > 32 {
			reply(w, nil, fmt.Errorf("current must be 0..32 A (0 = no user limit)"))
			return
		}
		c.SetUserMax(a)
		reply(w, c.Snapshot(), nil)
	})
	mux.HandleFunc("POST /api/session/{op}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("op") {
		case "start":
			c.StartSession()
		case "stop":
			c.StopSession()
		default:
			reply(w, nil, fmt.Errorf("start or stop"))
			return
		}
		reply(w, c.Snapshot(), nil)
	})
	mux.HandleFunc("GET /api/box/config", func(w http.ResponseWriter, r *http.Request) {
		var keys []string
		if k := r.URL.Query().Get("keys"); k != "" {
			keys = strings.Split(k, ",")
		}
		res, err := c.GetConfiguration(keys)
		out := map[string]string{}
		for _, k := range res {
			v := ""
			if k.Value != nil {
				v = *k.Value
			}
			if k.Readonly {
				v += " (read-only)"
			}
			out[k.Key] = v
		}
		reply(w, out, err)
	})
	mux.HandleFunc("POST /api/box/config", func(w http.ResponseWriter, r *http.Request) {
		key, value := r.URL.Query().Get("key"), r.URL.Query().Get("value")
		if key == "" {
			reply(w, nil, fmt.Errorf("?key=...&value=..."))
			return
		}
		st, err := c.ChangeConfiguration(key, value)
		reply(w, map[string]string{"key": key, "value": value, "status": st}, err)
	})
	mux.HandleFunc("POST /api/box/reset/{kind}", func(w http.ResponseWriter, r *http.Request) {
		kind := strings.ToUpper(r.PathValue("kind")[:1]) + r.PathValue("kind")[1:]
		if kind != "Soft" && kind != "Hard" {
			reply(w, nil, fmt.Errorf("soft or hard"))
			return
		}
		st, err := c.Reset(kind)
		reply(w, map[string]string{"status": st}, err)
	})
	if testAPI {
		// simulated §14a signal, until the EEBus side exists: POST ?w=4200[&for=120s], DELETE to end
		mux.HandleFunc("POST /api/test/gridlimit", func(w http.ResponseWriter, r *http.Request) {
			wv, err := strconv.ParseFloat(r.URL.Query().Get("w"), 64)
			if err != nil || wv <= 0 {
				reply(w, nil, fmt.Errorf("?w=<watts>"))
				return
			}
			c.SetGridLimit(box.GridLimit{Active: true, W: wv, Source: "test"})
			if d, err := time.ParseDuration(r.URL.Query().Get("for")); err == nil && d > 0 {
				time.AfterFunc(d, func() { c.SetGridLimit(box.GridLimit{}) })
			}
			reply(w, c.Snapshot(), nil)
		})
		mux.HandleFunc("DELETE /api/test/gridlimit", func(w http.ResponseWriter, r *http.Request) {
			c.SetGridLimit(box.GridLimit{})
			reply(w, c.Snapshot(), nil)
		})
	}
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("http", "err", err)
	}
}
