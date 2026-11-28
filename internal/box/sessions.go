package box

// Charging session history for Home Assistant: the last MaxSessions finished sessions plus the one
// running, kept in state.json so they survive restarts of the bridge.

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/types"
)

// MaxSessions is how many finished sessions are kept.
const MaxSessions = 20

// Session is one charging session as shown in Home Assistant.
type Session struct {
	Tx           int     `json:"tx"`
	Start        string  `json:"start,omitempty"` // RFC 3339, local time
	End          string  `json:"end,omitempty"`
	KWh          float64 `json:"kwh"`
	Minutes      int     `json:"minutes"`
	Card         string  `json:"card,omitempty"`    // RFID tag, or "auto": the bridge started it on plug-in
	Reason       string  `json:"reason,omitempty"`  // why it ended (OCPP stop reason)
	Partial      bool    `json:"partial,omitempty"` // the bridge saw only part of it
	MeterStartWh float64 `json:"meter_start_wh"`    // the box's energy register at the start, -1 = unknown
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// stamp is the box's own timestamp when it sent a plausible one: the Pi has no clock battery and
// may still run on the time of its last shutdown right after a boot (2026-11-27: 08:56 for 09:15).
func (c *Controller) stamp(dt *types.DateTime) time.Time {
	if dt != nil && dt.Year() > 2020 {
		return dt.Time.Local()
	}
	return c.now()
}

func (c *Controller) sessionCard(tag string) string {
	if tag == "" {
		return ""
	}
	if tag == c.cfg.IdTag {
		return "auto"
	}
	return tag
}

// openSessionLocked starts the running session (from StartTransaction, or a session the bridge adopts).
func (c *Controller) openSessionLocked(tx int, start time.Time, meterWh float64, card string, partial bool) {
	if c.st.openSess != nil && c.st.openSess.Tx == tx {
		return
	}
	c.st.openSess = &Session{Tx: tx, Start: start.Format(time.RFC3339), MeterStartWh: meterWh, Card: card, Partial: partial}
}

// finish fills in the end of a session: energy from the box's register, duration, reason.
func finish(s *Session, end time.Time, meterStopWh float64, reason, card string) {
	s.End = end.Format(time.RFC3339)
	if s.MeterStartWh >= 0 && meterStopWh >= s.MeterStartWh {
		s.KWh = round3((meterStopWh - s.MeterStartWh) / 1000)
	}
	if st, err := time.Parse(time.RFC3339, s.Start); err == nil && end.After(st) {
		s.Minutes = int(end.Sub(st).Round(time.Minute) / time.Minute)
	}
	if s.Card == "" {
		s.Card = card
	}
	s.Reason = reason
}

// closeSessionLocked moves the running session into the history.
func (c *Controller) closeSessionLocked(tx int, end time.Time, meterStopWh float64, reason, tag string) {
	st := &c.st
	if slices.ContainsFunc(st.sessions, func(s Session) bool { return s.Tx == tx }) {
		return // a StopTransaction replayed after a reconnect
	}
	ses := Session{Tx: tx, Partial: true, MeterStartWh: -1}
	if st.openSess != nil && st.openSess.Tx == tx {
		ses = *st.openSess
		st.openSess = nil
	}
	finish(&ses, end, meterStopWh, reason, c.sessionCard(tag))
	st.sessions = append([]Session{ses}, st.sessions...)
	if len(st.sessions) > MaxSessions {
		st.sessions = st.sessions[:MaxSessions]
	}
}

// sessionKWhLocked is the energy of the running session so far (0 without one).
func (c *Controller) sessionKWhLocked() float64 {
	o := c.st.openSess
	if o == nil || o.MeterStartWh < 0 || c.st.energyWh < o.MeterStartWh {
		return 0
	}
	return round3((c.st.energyWh - o.MeterStartWh) / 1000)
}

func (c *Controller) sessionsLocked() []Session {
	return append([]Session{}, c.st.sessions...)
}

// ImportSessions fills an empty history from the bridge's event log (events-YYYY-MM.jsonl in dir),
// so the sessions from before this feature show up at once. It returns how many it found.
func (c *Controller) ImportSessions(dir string) int {
	c.mu.Lock()
	have := len(c.st.sessions) > 0
	c.mu.Unlock()
	if have || dir == "" {
		return 0
	}
	files, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	slices.Sort(files)
	type event struct {
		Event    string  `json:"event"`
		Time     string  `json:"time"`
		Tx       int     `json:"tx"`
		IdTag    string  `json:"id_tag"`
		MeterWh  float64 `json:"meter_wh"`
		Reason   string  `json:"reason"`
		Accepted *bool   `json:"accepted"`
	}
	open := map[int]Session{}
	var done []Session
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			var e event
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, e.Time)
			if err != nil {
				continue
			}
			switch e.Event {
			case "session_start":
				if e.Accepted != nil && !*e.Accepted {
					continue
				}
				open[e.Tx] = Session{Tx: e.Tx, Start: t.Format(time.RFC3339), MeterStartWh: e.MeterWh, Card: c.sessionCard(e.IdTag)}
			case "session_adopted":
				if _, ok := open[e.Tx]; !ok {
					open[e.Tx] = Session{Tx: e.Tx, Start: t.Format(time.RFC3339), MeterStartWh: -1, Partial: true}
				}
			case "session_stop":
				s, ok := open[e.Tx]
				if !ok {
					s = Session{Tx: e.Tx, Partial: true, MeterStartWh: -1}
				}
				delete(open, e.Tx)
				finish(&s, t, e.MeterWh, e.Reason, c.sessionCard(e.IdTag))
				done = append(done, s)
			}
		}
		fh.Close()
	}
	slices.Reverse(done)
	if len(done) > MaxSessions {
		done = done[:MaxSessions]
	}
	c.mu.Lock()
	if len(c.st.sessions) == 0 {
		c.st.sessions = done
	}
	c.mu.Unlock()
	c.save()
	return len(done)
}
