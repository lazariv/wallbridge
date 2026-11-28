// boxsim: a simulated AXIbox (EN+ AC011K) for trying the bridge (or evcc) without the real box.
//
//	boxsim -url ws://127.0.0.1:8887 -http 127.0.0.1:7072
//	curl -X POST '127.0.0.1:7072/plug?phases=3'    then /unplug /full?on=1 /climate?on=1 /tap?tag=a1b2c3d4 /reboot
//	curl 127.0.0.1:7072/state
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lazariv/wallbridge/internal/boxsim"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:8887", "central system URL (without station id)")
	id := flag.String("id", "SN1234567890ABCD", "station id")
	listen := flag.String("http", "127.0.0.1:7072", "control API")
	report := flag.Duration("report", 10*time.Second, "report interval (real box: 10s)")
	minA := flag.Float64("min", 8, "box minimum current")
	resume := flag.String("resume-by", "restart", "what resumes the box after 0 A: txprofile, restart, availability or none")
	flag.Parse()

	q := boxsim.RealBox()
	q.Report = *report
	q.MinA = *minA
	if *resume == "none" {
		q.ResumeBy, q.RestartInFinishing = "", false
	} else {
		q.ResumeBy = *resume
	}
	sim := boxsim.New(*id, *url, q)
	sim.Log = func(s string) { slog.Info(s) }
	for {
		if err := sim.Start(); err != nil {
			slog.Warn("connect", "err", err)
			time.Sleep(5 * time.Second)
			continue
		}
		break
	}
	slog.Info("simulated box connected", "url", *url, "id", *id)

	on := func(r *http.Request) bool { v := r.URL.Query().Get("on"); return v == "1" || v == "true" }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /plug", func(w http.ResponseWriter, r *http.Request) {
		ph, _ := strconv.Atoi(r.URL.Query().Get("phases"))
		if ph < 1 || ph > 3 {
			ph = 2
		}
		sim.Plug(boxsim.Car{Phases: ph, MaxA: 16, ClimateA: 3})
	})
	mux.HandleFunc("POST /unplug", func(http.ResponseWriter, *http.Request) { sim.Unplug() })
	mux.HandleFunc("POST /full", func(w http.ResponseWriter, r *http.Request) { sim.SetFull(on(r)) })
	mux.HandleFunc("POST /climate", func(w http.ResponseWriter, r *http.Request) { sim.SetClimate(on(r)) })
	mux.HandleFunc("POST /tap", func(w http.ResponseWriter, r *http.Request) { sim.TapCard(r.URL.Query().Get("tag")) })
	mux.HandleFunc("POST /reboot", func(http.ResponseWriter, *http.Request) { _ = sim.Reboot() })
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sim.State())
	})
	go func() {
		if err := http.ListenAndServe(*listen, mux); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	sim.Stop()
}
