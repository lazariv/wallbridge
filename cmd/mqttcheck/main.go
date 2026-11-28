// mqttcheck: can the bridge log in to Home Assistant's MQTT broker? Never prints the password.
//
//	mqttcheck -broker tcp://homeassistant.local:1883 -user wallbridge -password-file /etc/wallbridge/mqtt-password
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func main() {
	broker := flag.String("broker", "tcp://homeassistant.local:1883", "broker URL")
	user := flag.String("user", "wallbridge", "user")
	pwFile := flag.String("password-file", "", "file with the password")
	flag.Parse()
	b, err := os.ReadFile(*pwFile)
	if err != nil {
		fmt.Println("password file:", err)
		os.Exit(2)
	}
	pw := strings.TrimSpace(string(b))
	got := make(chan string, 1)
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(*broker).SetClientID("wallbridge-check").
		SetUsername(*user).SetPassword(pw).SetConnectTimeout(10 * time.Second))
	t := c.Connect()
	if !t.WaitTimeout(15*time.Second) || t.Error() != nil {
		fmt.Println("login FAILED:", t.Error())
		os.Exit(1)
	}
	fmt.Printf("login OK as %q on %s\n", *user, *broker)
	c.Subscribe("wallbridge/check", 1, func(_ mqtt.Client, m mqtt.Message) { got <- string(m.Payload()) }).Wait()
	c.Publish("wallbridge/check", 1, false, "hello from wallbridge").Wait()
	select {
	case p := <-got:
		fmt.Println("publish/subscribe OK:", p)
	case <-time.After(5 * time.Second):
		fmt.Println("publish/subscribe FAILED: no echo (ACL?)")
		os.Exit(1)
	}
	c.Disconnect(200)
}
