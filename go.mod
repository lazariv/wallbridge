module github.com/lazariv/wallbridge

go 1.26.1

require (
	github.com/eclipse/paho.mqtt.golang v1.5.1
	github.com/enbility/eebus-go v0.7.1-0.20260720111250-363db3c5c262
	github.com/enbility/ship-go v0.6.1-0.20260720110450-0aa90f64ac76
	github.com/enbility/spine-go v0.7.1-0.20260629113257-b3bcc643f323
	github.com/lorenzodonini/ocpp-go v0.19.0
	github.com/mochi-mqtt/server/v2 v2.7.9
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/enbility/go-avahi v0.0.0-20240909195612-d5de6b280d7a // indirect
	github.com/enbility/zeroconf/v2 v2.0.0-20240920094356-be1cae74fda6 // indirect
	github.com/go-playground/locales v0.12.1 // indirect
	github.com/go-playground/universal-translator v0.16.0 // indirect
	github.com/godbus/dbus/v5 v5.2.2 // indirect
	github.com/golanguzb70/lrucache v1.2.0 // indirect
	github.com/gorilla/mux v1.8.1 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/govalues/decimal v0.1.36 // indirect
	github.com/leodido/go-urn v1.1.0 // indirect
	github.com/miekg/dns v1.1.72 // indirect
	github.com/relvacode/iso8601 v1.6.0 // indirect
	github.com/rickb777/period v1.0.22 // indirect
	github.com/rickb777/plural v1.4.7 // indirect
	github.com/rs/xid v1.4.0 // indirect
	gitlab.com/c0b/go-ordered-json v0.0.0-20201030195603-febf46534d5a // indirect
	golang.org/x/mod v0.33.0 // indirect
	golang.org/x/net v0.50.0 // indirect
	golang.org/x/sync v0.19.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
	golang.org/x/tools v0.42.0 // indirect
	gopkg.in/go-playground/validator.v9 v9.30.0 // indirect
)

// same EEBus stack as evcc (forks with fixes for real Steuerboxes), pinned to evcc's versions
replace github.com/enbility/spine-go => github.com/andig/spine-go v0.7.1-0.20261105090651-157b61ff0ace

replace github.com/enbility/eebus-go => github.com/andig/eebus-go v0.0.0-20260930172701-f8d6395986ba

replace github.com/enbility/ship-go => github.com/andig/ship-go v0.6.1-0.20261105091126-6d7902ac41a1
