package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	mqttsrv "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"

	"github.com/lazariv/wallbridge/internal/control"
	"github.com/lazariv/wallbridge/internal/ha"
)

func startBroker(t *testing.T) string {
	t.Helper()
	port := freePort(t)
	srv := mqttsrv.New(nil)
	_ = srv.AddHook(new(auth.AllowHook), nil)
	if err := srv.AddListener(listeners.NewTCP(listeners.Config{ID: "t", Address: fmt.Sprintf("127.0.0.1:%d", port)})); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	waitPort(t, port)
	return fmt.Sprintf("tcp://127.0.0.1:%d", port)
}

// watcher stands in for Home Assistant: it records the last message per topic.
type watcher struct {
	mu   sync.Mutex
	last map[string]string
	c    mqtt.Client
}

func newWatcher(t *testing.T, broker string) *watcher {
	w := &watcher{last: map[string]string{}}
	w.c = mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("ha-test"))
	if tok := w.c.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatal("watcher connect", tok.Error())
	}
	w.c.Subscribe("#", 1, func(_ mqtt.Client, m mqtt.Message) {
		w.mu.Lock()
		w.last[m.Topic()] = string(m.Payload())
		w.mu.Unlock()
	}).Wait()
	t.Cleanup(func() { w.c.Disconnect(100) })
	return w
}

func (w *watcher) get(topic string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last[topic]
}

func (w *watcher) find(prefix, suffix string) (string, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, v := range w.last {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			return k, v
		}
	}
	return "", ""
}

func (w *watcher) state(t *testing.T) map[string]interface{} {
	m := map[string]interface{}{}
	_ = json.Unmarshal([]byte(w.get("wallbridge/state")), &m)
	return m
}

func (w *watcher) send(topic, payload string) {
	w.c.Publish(topic, 1, false, payload).WaitTimeout(2 * time.Second)
}

func TestHomeAssistant(t *testing.T) {
	c, sim := setup(t, fastQuirks("txprofile"), control.DefaultSettings())
	broker := startBroker(t)
	w := newWatcher(t, broker)
	link := ha.New(ha.Config{Broker: broker, ClientID: "wb-test", Version: "test", Settings: control.DefaultSettings(),
		Interval: 100 * time.Millisecond}, c)
	go link.Run()

	// discovery and availability
	eventually(t, 3*time.Second, "online", func() bool { return w.get("wallbridge/status") == "online" })
	eventually(t, 3*time.Second, "mode select discovered", func() bool {
		_, v := w.find("homeassistant/select/", "/mode/config")
		return strings.Contains(v, `"command_topic":"wallbridge/set/mode"`)
	})
	w.mu.Lock()
	n := 0
	for k, v := range w.last {
		if !strings.HasPrefix(k, "homeassistant/") || !strings.HasSuffix(k, "/config") {
			continue
		}
		n++
		var cfg map[string]interface{}
		if err := json.Unmarshal([]byte(v), &cfg); err != nil {
			t.Errorf("%s: invalid JSON", k)
		}
		for _, f := range []string{"unique_id", "name", "availability_topic", "device"} {
			if cfg[f] == nil {
				t.Errorf("%s: no %s", k, f)
			}
		}
	}
	w.mu.Unlock()
	if n < 25 {
		t.Fatalf("only %d entities discovered", n)
	}
	t.Logf("%d entities discovered", n)

	// state follows the box
	sim.Plug(car(2))
	eventually(t, 3*time.Second, "HA sees charging", func() bool { return w.state(t)["status"] == "Charging" })

	// commands
	w.send("wallbridge/set/max_current", "10")
	eventually(t, 3*time.Second, "10 A", charging(sim, 10))
	w.send("wallbridge/set/max_current", "16")
	eventually(t, 3*time.Second, "16 A", charging(sim, 16))
	w.send("wallbridge/set/mode", "off")
	eventually(t, 3*time.Second, "off", func() bool { return sim.State().PilotA == 0 })
	w.send("wallbridge/set/mode", "fast")
	eventually(t, 8*time.Second, "charging again", charging(sim, 16))
	w.send("wallbridge/set/session", "stop")
	eventually(t, 3*time.Second, "stopped", func() bool { return sim.State().TxID == 0 && w.state(t)["user_stopped"] == true })
	w.send("wallbridge/set/session", "start")
	eventually(t, 3*time.Second, "started", charging(sim, 16))

	// box settings: allowed key changes, others are refused
	eventually(t, 3*time.Second, "box config published", func() bool { return strings.Contains(w.get("wallbridge/box_config"), "MeterValueSampleInterval") })
	w.send("wallbridge/set/box_config/MeterValueSampleInterval", "15")
	eventually(t, 3*time.Second, "interval 15", func() bool {
		return strings.Contains(w.get("wallbridge/box_config"), `"MeterValueSampleInterval":"15"`)
	})
	w.send("wallbridge/set/box_config/AuthorizeRemoteTxRequests", "true")
	time.Sleep(300 * time.Millisecond)
	if keys, _ := c.GetConfiguration([]string{"AuthorizeRemoteTxRequests"}); len(keys) == 1 && *keys[0].Value == "true" {
		t.Fatal("HA changed a key that is not allowed")
	}

	// a §14a limit cannot be raised from HA
	c.SetGridLimit(gridLimit(4200))
	eventually(t, 3*time.Second, "8 A under the limit (box step)", charging(sim, 8))
	w.send("wallbridge/set/max_current", "16")
	time.Sleep(500 * time.Millisecond)
	if p := sim.State().PilotA; p > 9 {
		t.Fatalf("HA raised the current above the §14a limit: %g A", p)
	}
	eventually(t, 3*time.Second, "HA shows the limit", func() bool {
		g, _ := w.state(t)["grid_limit"].(map[string]interface{})
		return g != nil && g["active"] == true
	})

	// last will
	link.Stop()
	eventually(t, 3*time.Second, "offline", func() bool { return w.get("wallbridge/status") == "offline" })
}
