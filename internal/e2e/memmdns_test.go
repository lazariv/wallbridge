package e2e

import (
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/enbility/eebus-go/service"
	shipapi "github.com/enbility/ship-go/api"
	"github.com/enbility/ship-go/mdns"
)

// memNet is an in-memory mDNS "network": every provider sees what the others announce, at once
// and deterministically (Go zeroconf on macOS is unreliable in tests; the Pi uses Avahi).
type memNet struct {
	mu        sync.Mutex
	providers []*memProvider
	entries   map[string]memEntry
	next      int
}

type memEntry struct {
	owner       *memProvider
	serviceType string
	name        string
	port        int
	txt         map[string]string
}

type memProvider struct {
	net *memNet
	cb  shipapi.MdnsResolveCB
}

func (n *memNet) provider() *memProvider {
	p := &memProvider{net: n}
	n.mu.Lock()
	n.providers = append(n.providers, p)
	if n.entries == nil {
		n.entries = map[string]memEntry{}
	}
	n.mu.Unlock()
	return p
}

func (e memEntry) report(cb shipapi.MdnsResolveCB, remove bool) {
	cb(e.txt, e.name, "localhost", e.serviceType, []net.IP{net.IPv4(127, 0, 0, 1)}, e.port, remove)
}

func (p *memProvider) Start(_ shipapi.PairingMode, _ bool, cb shipapi.MdnsResolveCB) bool {
	p.net.mu.Lock()
	p.cb = cb
	var others []memEntry
	for _, e := range p.net.entries {
		if e.owner != p {
			others = append(others, e)
		}
	}
	p.net.mu.Unlock()
	for _, e := range others {
		e.report(cb, false)
	}
	return true
}

func (p *memProvider) Shutdown() {}

func (p *memProvider) AnnounceService(serviceType, name string, port int, txt []string) (string, error) {
	m := map[string]string{}
	for _, kv := range txt {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	e := memEntry{owner: p, serviceType: serviceType, name: name, port: port, txt: m}
	p.net.mu.Lock()
	p.net.next++
	id := strconv.Itoa(p.net.next)
	p.net.entries[id] = e
	var cbs []shipapi.MdnsResolveCB
	for _, o := range p.net.providers {
		if o != p && o.cb != nil {
			cbs = append(cbs, o.cb)
		}
	}
	p.net.mu.Unlock()
	for _, cb := range cbs {
		go e.report(cb, false)
	}
	return id, nil
}

func (p *memProvider) UnannounceService(id string) error {
	p.net.mu.Lock()
	e, ok := p.net.entries[id]
	delete(p.net.entries, id)
	var cbs []shipapi.MdnsResolveCB
	for _, o := range p.net.providers {
		if o != p && o.cb != nil {
			cbs = append(cbs, o.cb)
		}
	}
	p.net.mu.Unlock()
	if ok {
		for _, cb := range cbs {
			go e.report(cb, true)
		}
	}
	return nil
}

// injectMdns puts the in-memory provider into an eebus-go service (between Setup and Start).
// eebus-go keeps its mDNS manager private, hence reflection - test code only.
func injectMdns(t *testing.T, svc *service.Service, p shipapi.MdnsProviderInterface) {
	t.Helper()
	f := reflect.ValueOf(svc).Elem().FieldByName("mdns")
	f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	m, ok := f.Interface().(*mdns.MdnsManager)
	if !ok {
		t.Fatalf("unexpected mDNS manager type %T", f.Interface())
	}
	m.SetMdnsProvider(p)
}
