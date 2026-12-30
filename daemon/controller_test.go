package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// fakeRadio answers record requests with records captured from the real
// system, and records everything that would have been transmitted.
type fakeRadio struct {
	mu      sync.Mutex
	records map[byte][]byte // address -> record payload
	sent    [][]byte
	pending [][]byte
}

var chanToAddr = map[byte]byte{0x11: 0x35, 0x12: 0x4A, 0x14: 0x74, 0x15: 0x89, 0x16: 0x9E, 0x17: 0xB3, 0x18: 0xC8, 0x19: 0xDD, 0x1A: 0xF2, 0x10: 0x22}

func (f *fakeRadio) Run(func([]byte)) {}

func (f *fakeRadio) Send(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, append([]byte{}, p...))
	if len(p) == 15 && p[4] == 0x1F && p[5] == 0x80 && p[12] != 0 {
		if rec, ok := f.records[chanToAddr[p[12]&0x7F]]; ok {
			f.pending = append(f.pending, rec)
		}
	}
	return nil
}

func (f *fakeRadio) take() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pending
	f.pending = nil
	return p
}

func loadRecords(t *testing.T) map[byte][]byte {
	b, err := os.ReadFile("testdata_records.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	json.Unmarshal(b, &m)
	out := map[byte][]byte{}
	for k, v := range m {
		a, _ := hex.DecodeString(k)
		p, _ := hex.DecodeString(v)
		out[a[0]] = p
	}
	return out
}

func TestControllerReplay(t *testing.T) {
	data, err := os.ReadFile("testdata_probe.bin")
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeRadio{records: loadRecords(t)}
	var msgs []string
	pub := func(typ string, d any) { msgs = append(msgs, string(encode(typ, d))) }
	c := NewController(fr, t.Logf, pub, 0)

	var framer Framer
	frames := framer.Push(data, true)
	if framer.Dropped != 0 {
		t.Fatalf("framer dropped %d bytes", framer.Dropped)
	}
	for _, p := range frames {
		c.Handle(p)
		for _, rec := range fr.take() {
			c.Handle(rec)
		}
		time.Sleep(time.Millisecond)
	}
	snap := c.Snapshot()
	b, _ := json.MarshalIndent(snap, "", " ")
	t.Logf("snapshot:\n%s", b)
	if len(snap.Rooms) != 9 {
		t.Errorf("expected 9 rooms, got %d", len(snap.Rooms))
	}
	for _, r := range snap.Rooms {
		if r.Temperature == nil || r.Setpoint == nil || r.Name == "" {
			t.Errorf("incomplete room %+v", r)
		}
	}
	if snap.System.OutdoorTemperature == nil || snap.System.AverageTemperature == nil {
		t.Errorf("system temperatures missing")
	}
	acks, reqs := 0, 0
	for _, s := range fr.sent {
		if len(s) == 15 {
			acks++
			if s[12] != 0 {
				reqs++
			}
		}
	}
	t.Logf("sent %d acks (%d with requests), %d messages published, rejected data frames %d", acks, reqs, len(msgs), snap.Status.Rejected)
	for _, m := range msgs {
		if strings.Contains(m, `"type":"room"`) && strings.Contains(m, `"name":""`) {
			t.Errorf("room published without name: %s", m)
		}
	}
}

func TestWrongPairingRejected(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, 0)
	// Learn two rooms from their records.
	c.names[0x12], c.names[0x14] = "K-E-V", "Sovrum 2"
	c.Handle(fr.records[0x4A])
	c.Handle(fr.records[0x74])
	before := *c.rooms[0x4A].Temperature

	// Header for K-E-V followed by Sovrum 2's data frame (bitmask 0008):
	// exactly the mix-up the original firmware makes. Must be rejected.
	header := mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00")
	data := mustHex("14 FF 3C 1A 01 17 16 00 41 80 00 04 00 02 F0 7F FF 90 00 00 00 00 00 00 00 00 00 00 08")
	c.Handle(header)
	c.Handle(data)
	if *c.rooms[0x4A].Temperature != before {
		t.Fatalf("K-E-V temperature changed from %.1f to %.1f by another room's data frame", before, *c.rooms[0x4A].Temperature)
	}
	if c.rejected != 1 {
		t.Fatalf("expected 1 rejected frame, got %d", c.rejected)
	}
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

func TestSetpointWrite(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	c.nextSystem = time.Now().Add(time.Hour)

	var result error = errors.New("not called")
	c.SetSetpoint("4a", 24.5, func(err error) { result = err })

	// 1. The next name-frame ack must flag channel 0x12 in byte [11].
	name := mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00")
	c.Handle(name)
	ack := fr.sent[len(fr.sent)-1]
	if want := mustHex("14 FF 3C 1A 1F 80 08 00 00 00 00 92 00 00 00"); string(ack) != string(want) {
		t.Fatalf("ack = % X, want % X", ack, want)
	}

	// 2-3. The I-167 asks; we must answer exactly like the original firmware did.
	c.Handle(mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08"))
	got := fr.sent[len(fr.sent)-1]
	want := mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 00 00 00 00 00")
	if string(got) != string(want) {
		t.Fatalf("setpoint frame\n got % X\nwant % X", got, want)
	}
	if crc := withCRC(got); crc[len(crc)-2] != 0xBB || crc[len(crc)-1] != 0xA3 {
		t.Fatalf("CRC % X, captured frame had BB A3", crc[len(crc)-2:])
	}
	if result == nil {
		t.Fatal("confirmed too early")
	}

	// 4. The controller's header with the new setpoint confirms it.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 00"))
	if result != nil {
		t.Fatalf("write not confirmed: %v", result)
	}
	if *c.rooms[0x4A].Setpoint != 24.5 {
		t.Fatalf("setpoint = %v", *c.rooms[0x4A].Setpoint)
	}
	if len(c.writes) != 0 {
		t.Fatal("pending write not cleared")
	}
}

func TestSetpointValidation(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	for _, tc := range []struct {
		id string
		v  float64
	}{{"4a", 30}, {"4a", 10}, {"99", 22}, {"zz", 22}} {
		var got error
		c.SetSetpoint(tc.id, tc.v, func(err error) { got = err })
		if got == nil {
			t.Errorf("%s %.1f: expected an error", tc.id, tc.v)
		}
	}
}

func TestHeatingFlag(t *testing.T) {
	data, _ := os.ReadFile("testdata_probe.bin")
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, 0)
	var framer Framer
	for _, p := range framer.Push(data, true) {
		c.Handle(p)
		for _, rec := range fr.take() {
			c.Handle(rec)
		}
	}
	// From Home Assistant at the time: Klädvård and Sovrum 1 idle, the rest heating.
	want := map[byte]bool{0x35: false, 0x9E: false, 0x4A: true, 0x74: true, 0x89: true, 0xB3: true, 0xC8: true, 0xDD: true, 0xF2: true}
	for addr, w := range want {
		r := c.rooms[addr]
		if r == nil || r.Heating == nil || *r.Heating != w {
			t.Errorf("room 0x%02X heating = %v, want %v", addr, r.Heating, w)
		}
	}
}

func TestExternalSetpointLogged(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	c.nextSystem = time.Now().Add(time.Hour)

	// Our own write: confirmed, but not reported as an external change.
	c.SetSetpoint("4a", 24.5, func(error) {})
	c.Handle(mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 12 00 00 00 00 4B 2D 45 2D 56 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00"))
	c.Handle(mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08"))
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 00"))
	for _, l := range logs {
		if strings.Contains(l, "changed on the system") {
			t.Fatalf("own write logged as external: %s", l)
		}
	}
	// Someone changes it on the I-167: 22.0 °C (0x02CC).
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 02 CC 00 00"))
	found := false
	for _, l := range logs {
		if strings.Contains(l, "setpoint for K-E-V changed from 24.5 to 22.0") {
			found = true
		}
	}
	if !found {
		t.Fatalf("external change not logged: %v", logs)
	}
}

func TestBypassFlag(t *testing.T) {
	data, _ := os.ReadFile("testdata_probe.bin")
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, 0)
	var framer Framer
	for _, p := range framer.Push(data, true) {
		c.Handle(p)
		for _, rec := range fr.take() {
			c.Handle(rec)
		}
	}
	// Bypass is enabled for WC and Badrum only (matches the I-167 and RTL-SDR).
	for addr, r := range c.rooms {
		want := addr == 0x89 || addr == 0xB3
		if r.Bypass == nil || *r.Bypass != want {
			t.Errorf("%s (0x%02X) bypass = %v, want %v", r.Name, addr, r.Bypass, want)
		}
	}
}

func TestAlarmRegisterLogged(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12], c.names[0x14] = "K-E-V", "Sovrum 2"
	c.Handle(fr.records[0x4A])
	c.Handle(fr.records[0x74])
	if got := c.rooms[0x74].Registers["3e"]; got != "8000" {
		t.Fatalf("Sovrum 2 alarm register = %q, want 8000", got)
	}
	// K-E-V header + data frame with the radio alarm bit 0x0020 in 3E.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00"))
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 00 41 00 20 04 00 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	want := "alarm register (3e) for K-E-V changed 0000 -> 0020"
	found := false
	for _, l := range logs {
		if l == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing %q in %v", want, logs)
	}
	if c.Snapshot().Rooms[0].Registers == nil {
		t.Fatal("registers missing from snapshot")
	}
}

func TestRawToCTruncates(t *testing.T) {
	cases := []struct {
		raw  int16
		want float64
	}{
		{730, 22.7},  // 22.78 °C, the I-167 shows 22.7
		{731, 22.8},  // 22.83
		{713, 21.8},  // 21.83
		{714, 21.8},  // 21.89
		{770, 25.0},  // setpoint 25.0, exact
		{761, 24.5},  // setpoint 24.5, exact
		{590, 15.0},  // limit 15.0, exact
		{320, 0.0},   // 32.0 °F
		{310, -0.5},  // 31.0 °F = -0.56 °C
		{140, -10.0}, // 14.0 °F, exact
		{139, -10.0}, // 13.9 °F = -10.06 °C
	}
	for _, c := range cases {
		if got := rawToC(c.raw); got != c.want {
			t.Errorf("rawToC(%d) = %v, want %v", c.raw, got, c.want)
		}
	}
	// every half degree used for setpoints round-trips exactly
	for v := 5.0; v <= 35.0; v += 0.5 {
		if got := rawToC(int16(cToRaw(v))); got != v {
			t.Errorf("setpoint %.1f round-trips to %v", v, got)
		}
	}
}

func TestDeviceTemperature(t *testing.T) {
	path := t.TempDir() + "/in_temp_input"
	if err := os.WriteFile(path, []byte("65217\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	pub := func(typ string, d any) { msgs = append(msgs, string(encode(typ, d))) }
	c := NewController(&fakeRadio{}, t.Logf, pub, 0)

	c.setDeviceTemp(readDeviceTemp(path))
	c.setDeviceTemp(readDeviceTemp(path)) // unchanged: no second message
	if len(msgs) != 1 || msgs[0] != `{"type":"device","data":{"temperature":65.2}}` {
		t.Fatalf("messages = %v", msgs)
	}
	if s := c.Snapshot(); s.Device.Temperature == nil || *s.Device.Temperature != 65.2 {
		t.Fatalf("snapshot device = %+v", s.Device)
	}
	if v := readDeviceTemp(path + ".missing"); v != nil {
		t.Fatalf("missing sensor gave %v", *v)
	}
}

func hasLog(logs []string, want string) bool {
	for _, l := range logs {
		if l == want {
			return true
		}
	}
	return false
}

func TestRadioAlarm(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	r := c.rooms[0x4A]
	if r.RadioAlarm == nil || *r.RadioAlarm {
		t.Fatalf("radio alarm = %v, want false", r.RadioAlarm)
	}
	hdr := mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00")
	// As captured 2026-10-08: 3D 0041 -> 0241, 3E 0000 -> 0020.
	c.Handle(hdr)
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 02 41 00 20 04 00 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	if !*r.RadioAlarm || !hasLog(logs, "radio alarm for K-E-V: the controller has lost contact with the thermostat") {
		t.Fatalf("radio alarm not raised: %v", logs)
	}
	c.Handle(hdr)
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 00 41 00 00 04 00 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	if *r.RadioAlarm || !hasLog(logs, "radio alarm for K-E-V cleared") {
		t.Fatalf("radio alarm not cleared: %v", logs)
	}
	if b, _ := json.Marshal(r); !strings.Contains(string(b), `"radio_alarm":false`) {
		t.Fatalf("radio_alarm missing from JSON: %s", b)
	}
}

func TestSetpointOutsideLimitsIgnored(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	before := *c.rooms[0x4A].Setpoint
	// Header with setpoint 30.0 (03 5C) while the room's maximum is 25.0,
	// as seen while the I-167 restarted.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 03 5C 00 00"))
	if got := *c.rooms[0x4A].Setpoint; got != before {
		t.Fatalf("setpoint = %v, want %v kept", got, before)
	}
	if !hasLog(logs, "ignored setpoint 30.0 for K-E-V: outside the room's limits") {
		t.Fatalf("missing log: %v", logs)
	}
}

func TestLateSetpointConfirmation(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	var result error
	c.SetSetpoint("4a", 24.5, func(err error) { result = err })
	c.Handle(mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08")) // the I-167 fetches it
	// The write times out before the controller confirms it ...
	c.writes[0x4A].created = time.Now().Add(-3 * time.Minute)
	c.writeFlag(time.Now())
	if result == nil || len(c.writes) != 0 {
		t.Fatalf("write should have timed out: %v", result)
	}
	// ... and the new setpoint shows up shortly after.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 00"))
	if !hasLog(logs, "setpoint 24.5 confirmed for 0x4A after the write had timed out") {
		t.Fatalf("late confirmation not recognised: %v", logs)
	}
	for _, l := range logs {
		if strings.Contains(l, "changed on the system") {
			t.Fatalf("logged as external change: %q", l)
		}
	}
}

func TestBatteryAndTechnicalAlarms(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	r := c.rooms[0x4A]
	hdr := mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00")
	// 3E 0x0041: battery alarm (0x0040) and technical alarm (0x0001).
	c.Handle(hdr)
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 02 41 00 41 04 00 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	if !*r.BatteryAlarm || !*r.TechnicalAlarm || *r.RadioAlarm {
		t.Fatalf("battery %v technical %v radio %v", *r.BatteryAlarm, *r.TechnicalAlarm, *r.RadioAlarm)
	}
	for _, want := range []string{
		"battery alarm for K-E-V: replace the thermostat's batteries",
		"technical alarm for K-E-V",
	} {
		if !hasLog(logs, want) {
			t.Fatalf("missing %q in %v", want, logs)
		}
	}
	c.Handle(hdr)
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 00 41 00 00 04 00 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	if *r.BatteryAlarm || *r.TechnicalAlarm {
		t.Fatal("alarms not cleared")
	}
	if !hasLog(logs, "battery alarm for K-E-V cleared") || !hasLog(logs, "technical alarm for K-E-V cleared") {
		t.Fatalf("missing cleared logs: %v", logs)
	}
	b, _ := json.Marshal(r)
	for _, k := range []string{`"battery_alarm":false`, `"technical_alarm":false`} {
		if !strings.Contains(string(b), k) {
			t.Fatalf("%s missing from JSON: %s", k, b)
		}
	}
}

func TestSettingsRegister(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	r := c.rooms[0x4A]
	if got := r.Registers["35"]; got != "8800" {
		t.Fatalf("register 35 = %q, want 8800 (cooling + remote control allowed)", got)
	}
	// Cooling switched off on the I-167: settings block starts 08 00.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 08 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00"))
	if got := r.Registers["35"]; got != "0800" {
		t.Fatalf("register 35 = %q, want 0800", got)
	}
	if !hasLog(logs, "settings register (35) for K-E-V changed 8800 -> 0800") {
		t.Fatalf("missing log: %v", logs)
	}
}

func TestEcoStatus(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	r := c.rooms[0x4A]
	if r.EcoActive == nil || *r.EcoActive || r.EcoAllowed == nil {
		t.Fatalf("eco active %v allowed %v", r.EcoActive, r.EcoAllowed)
	}
	// As captured 2026-10-08 with the system on Away: 3D 0049, 3F 0008.
	c.Handle(mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 08 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00"))
	c.Handle(mustHex("14 FF 3C 1A 01 17 16 00 49 00 00 00 08 02 D0 7F FF 90 00 00 00 00 00 00 00 00 00 04 06"))
	if !*r.EcoActive || !*r.EcoAllowed {
		t.Fatalf("eco active %v allowed %v", *r.EcoActive, *r.EcoAllowed)
	}
	if _, ok := r.Registers["3c"]; !ok {
		t.Fatal("register 3c missing")
	}
}

func TestWriteKeepsEcoOffset(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	rec := append([]byte{}, fr.records[0x4A]...)
	rec[25], rec[26] = 0x00, 0x24 // ECO offset 2.0 °C, as set on the I-167 on 2026-10-08
	c.Handle(rec)
	if eo := c.rooms[0x4A].EcoOffset; eo == nil || *eo != 2.0 {
		t.Fatalf("eco_offset = %v, want 2.0", eo)
	}
	c.nextSystem = time.Now().Add(time.Hour)
	c.SetSetpoint("4a", 24.5, func(error) {})
	c.Handle(mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00"))
	c.Handle(mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08"))
	got := fr.sent[len(fr.sent)-1]
	want := mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 24 00 00 00 00")
	if string(got) != string(want) {
		t.Fatalf("setpoint frame\n got % X\nwant % X", got, want)
	}
}

func TestWriteNeedsEcoOffset(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	c.rooms[0x4A].ecoOffset = nil // e.g. only a header seen so far
	var got error
	c.SetSetpoint("4a", 24.5, func(err error) { got = err })
	if got == nil {
		t.Fatal("write accepted before the ECO offset was known")
	}
}

func TestWatchLogsChanges(t *testing.T) {
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(&fakeRadio{}, logf, func(string, any) {}, time.Hour)
	now := time.Now()
	c.watch("k", []byte{1, 2}, now)
	c.watch("k", []byte{1, 2}, now) // unchanged: not logged
	c.watch("k", []byte{1, 3}, now)
	if len(logs) != 2 || logs[1] != "watch k: 0103 (was 0102)" {
		t.Fatalf("logs = %v", logs)
	}
	for i := 0; i < 100; i++ {
		c.watch("k", []byte{byte(i), 9}, now)
	}
	if len(logs) > watchBurst {
		t.Fatalf("rate limit not applied: %d lines", len(logs))
	}
}

func TestEcoModeFromTouchScreen(t *testing.T) {
	var pubs []string
	pub := func(typ string, d any) { pubs = append(pubs, string(encode(typ, d))) }
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(&fakeRadio{}, logf, pub, time.Hour)
	// Captured 2026-10-08: Home, then Away 15 s after it was chosen on the I-167.
	home := mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 80 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 95 00 22 00 00 00 24 00 24")
	away := mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 88 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 95 00 33 00 00 00 24 00 24")
	c.Handle(home)
	if c.system.EcoMode == nil || *c.system.EcoMode {
		t.Fatal("ECO mode should be off")
	}
	c.Handle(away)
	if !*c.system.EcoMode || !hasLog(logs, "ECO mode (Home/Away on the I-167): true") {
		t.Fatalf("ECO mode not raised: %v", logs)
	}
	if last := pubs[len(pubs)-1]; !strings.Contains(last, `"eco_mode":true`) {
		t.Fatalf("system message = %s", last)
	}
	// The running clock alone must not produce watch lines.
	n := len(logs)
	away2 := append([]byte{}, away...)
	away2[35] = 0x40
	c.Handle(away2)
	if len(logs) != n {
		t.Fatalf("clock change logged: %v", logs[n:])
	}
}

func TestEcoModeWrite(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.nextSystem = time.Now().Add(time.Hour)
	name := mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00")
	query := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")

	var res []error
	done := func(err error) { res = append(res, err) }
	c.SetEcoMode(true, done)
	if len(res) != 1 || res[0] == nil {
		t.Fatal("must refuse before the I-167 has been heard")
	}
	res = nil

	// Captured 2026-10-08 14:41:49, Home.
	c.Handle(mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 80 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24"))
	c.SetEcoMode(false, done)
	if len(res) != 1 || res[0] != nil {
		t.Fatalf("already Home: %v", res)
	}
	res = nil

	c.SetEcoMode(true, done)
	c.Handle(name)
	if ack := fr.sent[len(fr.sent)-1]; ack[11] != 0x80 || ack[12] != 0 {
		t.Fatalf("ack = % X, want 80 in [11]", ack)
	}
	c.Handle(query)
	// What the original firmware sent for Away (its four trailing bytes
	// were not always zero; zeros worked for Home).
	want := mustHex("14 ff 3c 1a 1f 85 00 00 00 00 0e 88 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24 00 00 00 00")
	if got := fr.sent[len(fr.sent)-1]; !bytes.Equal(got, want) {
		t.Fatalf("reply\n got % x\nwant % x", got, want)
	}
	// Sent: not flagged again while waiting for the confirmation.
	c.Handle(name)
	if ack := fr.sent[len(fr.sent)-1]; ack[11] != 0 {
		t.Fatalf("flagged again: % X", ack)
	}
	if len(res) != 0 {
		t.Fatal("confirmed too early")
	}
	c.Handle(mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 88 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 ab 00 01 00 00 00 24 00 24"))
	if len(res) != 1 || res[0] != nil || !*c.system.EcoMode || c.ecoWrite != nil {
		t.Fatalf("not confirmed: %v %v", res, logs)
	}

	// A query with nothing pending is not answered.
	n := len(fr.sent)
	c.Handle(query)
	if len(fr.sent) != n {
		t.Fatal("answered without a pending change")
	}
}

func TestEcoModeWriteTimesOut(t *testing.T) {
	fr := &fakeRadio{}
	c := NewController(fr, func(string, ...any) {}, func(string, any) {}, time.Hour)
	c.Handle(mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 80 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24"))
	var got error
	c.SetEcoMode(true, func(err error) { got = err })
	c.ecoWrite.created = time.Now().Add(-3 * time.Minute)
	if f := c.ecoFlag(time.Now()); f != 0 || got == nil || c.ecoWrite != nil {
		t.Fatalf("flag %X, err %v", f, got)
	}
}

func TestEcoModeRequeueKeepsTimeout(t *testing.T) {
	fr := &fakeRadio{}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	c := NewController(fr, logf, func(string, any) {}, time.Hour)
	c.Handle(mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 88 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24"))
	var errs []error
	done := func(err error) { errs = append(errs, err) }
	c.SetEcoMode(false, done)
	created := time.Now().Add(-90 * time.Second)
	c.ecoWrite.created = created
	c.SetEcoMode(false, done)
	if len(errs) != 0 || !c.ecoWrite.created.Equal(created) || len(c.ecoWrite.dones) != 2 {
		t.Fatalf("re-queue: errs %v, created changed %v", errs, !c.ecoWrite.created.Equal(created))
	}
	// Progress is logged from the periodic tick, with the name frames seen.
	c.nextSystem = time.Now().Add(time.Hour)
	c.Handle(mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00"))
	c.ecoWrite.reported = time.Now().Add(-20 * time.Second)
	c.ecoTick(time.Now())
	if !strings.Contains(strings.Join(logs, "\n"), "1 name frames, 1 flagged; sent 0 times") {
		t.Fatalf("no progress line: %v", logs)
	}
	// The timeout is enforced by the tick even without acknowledgements,
	// and every caller gets the error.
	c.ecoTick(time.Now().Add(time.Minute))
	if len(errs) != 2 || errs[0] == nil || c.ecoWrite != nil {
		t.Fatalf("timeout: %v", errs)
	}
}

// The CRC of this record (logged 2026-10-08 14:08:20) ends in 00, and it
// checks out one byte short as well.
func TestFramerChecksumEndingInZero(t *testing.T) {
	rec := mustHex("14ff3c1a1f86010022001300310000ffff00050000012323fb0061000002c7000001e60000000000000000000101000000")
	wire := withCRC(rec)
	if len(rec) != 49 || wire[50] != 0 || !validFrame(wire[:50]) {
		t.Fatal("not the ambiguous frame this test needs")
	}
	next := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")
	stream := append(append([]byte{}, wire...), withCRC(next)...)
	for size := 1; size <= len(stream); size++ {
		var f Framer
		var got [][]byte
		for i := 0; i < len(stream); i += size {
			got = append(got, f.Push(stream[i:min(i+size, len(stream))], false)...)
		}
		if len(got) != 2 || !bytes.Equal(got[0], rec) || !bytes.Equal(got[1], next) || f.Dropped != 0 {
			t.Fatalf("chunks of %d: got % x, %d dropped", size, got, f.Dropped)
		}
	}
}

func TestFramerKnownTypesNeverCut(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for typ, n := range map[[2]byte]int{{0x1F, 0x80}: 36, {0x1F, 0x86}: 49, {0xFF, 0x17}: 43} {
		for i := 0; i < 5000; i++ {
			p := make([]byte, n)
			rnd.Read(p)
			copy(p, systemID)
			p[4], p[5] = typ[0], typ[1]
			var f Framer
			// complete at once: must not wait for more bytes
			if got := f.Push(withCRC(p), false); len(got) != 1 || !bytes.Equal(got[0], p) {
				t.Fatalf("% x\nbecame % x", p, got)
			}
		}
	}
}

// A frame that lost bytes must not hold up or swallow the next one.
func TestFramerRecoversFromLostBytes(t *testing.T) {
	next := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")
	broken := withCRC(make([]byte, 49))[:20]
	copy(broken, []byte{0x14, 0xFF, 0x3C, 0x1A, 0x1F, 0x86})
	var f Framer
	got := f.Push(append(broken, withCRC(next)...), false)
	got = append(got, f.Push(nil, true)...)
	if len(got) != 1 || !bytes.Equal(got[0], next) {
		t.Fatalf("got % x", got)
	}
}

func TestSilentRoomDoesNotBlockOthers(t *testing.T) {
	c := NewController(&fakeRadio{}, func(string, ...any) {}, func(string, any) {}, 0)
	now := time.Now()
	c.nextSystem = now.Add(1000 * time.Hour)
	for ch := byte(0x11); ch <= 0x19; ch++ {
		c.names[ch], c.chanAddr[ch] = "x", expectedAddr(ch)
	}
	c.names[0x1A] = "removed"
	asked := map[byte]int{}
	for i := 0; i < 103; i++ {
		now = now.Add(20 * time.Second)
		asked[c.nextRequest(now)&0x7F]++
	}
	for ch := byte(0x11); ch <= 0x19; ch++ {
		if asked[ch] != 10 {
			t.Fatalf("channel %02X asked %d times, want 10: %v", ch, asked[ch], asked)
		}
	}
	if asked[0x1A] != 13 {
		t.Fatalf("silent channel asked %d times, want 13", asked[0x1A])
	}
}

func TestSetpointTimesOutWhenRadioIsSilent(t *testing.T) {
	c := NewController(&fakeRadio{}, func(string, ...any) {}, func(string, any) {}, time.Hour)
	off := uint16(0)
	c.rooms[0x4A] = &Room{ID: "4a", addr: 0x4A, Channel: 0x12, Name: "K-E-V", block: append([]byte{0x08}, make([]byte, 11)...), ecoOffset: &off}
	var got error
	c.SetSetpoint("4a", 22, func(err error) { got = err })
	c.expireWrites(time.Now().Add(writeTimeout - time.Second))
	if got != nil {
		t.Fatal("timed out too early")
	}
	c.expireWrites(time.Now().Add(writeTimeout + time.Second))
	if got == nil || len(c.writes) != 0 {
		t.Fatalf("err %v, %d writes left", got, len(c.writes))
	}
}

func TestSameOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"":                           true, // Home Assistant
		"http://10.10.10.151:8765":   true,
		"https://example.com":        false,
		"http://10.10.10.151":        false,
		"null":                       false,
		"http://10.10.10.151:8765.x": false,
	} {
		r, _ := http.NewRequest("GET", "http://10.10.10.151:8765/ws", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if got := sameOrigin(r); got != want {
			t.Errorf("origin %q: %v, want %v", origin, got, want)
		}
	}
}

// While the radio loop runs the watchdog is fed; when it has stalled uhomed
// ends without disarming the watchdog.
func TestWatchdogFollowsRadioLoop(t *testing.T) {
	dev := t.TempDir() + "/watchdog"
	os.WriteFile(dev, nil, 0644)
	var idle atomic.Int64
	stalled := make(chan struct{})
	stopped := make(chan struct{})
	go feedWatchdog(dev, 5*time.Millisecond, func() time.Duration { return time.Duration(idle.Load()) },
		func() { close(stalled) }, make(chan struct{}), stopped)
	idle.Store(int64(radioStallLimit)) // at the limit is still fine
	select {
	case <-stalled:
		t.Fatal("gave up too early")
	case <-time.After(100 * time.Millisecond):
	}
	if b, _ := os.ReadFile(dev); len(b) < 3 {
		t.Fatalf("not fed: %q", b)
	}
	idle.Store(int64(radioStallLimit + time.Second))
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("did not react to a stalled radio loop")
	}
	<-stopped
	if b, _ := os.ReadFile(dev); strings.Contains(string(b), "V") {
		t.Fatalf("the watchdog was disarmed: %q", b)
	}
}

func TestWatchdogDisarmedOnStop(t *testing.T) {
	dev := t.TempDir() + "/watchdog"
	os.WriteFile(dev, nil, 0644)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go feedWatchdog(dev, time.Hour, func() time.Duration { return 0 }, func() { t.Error("stalled") }, stop, stopped)
	time.Sleep(20 * time.Millisecond)
	close(stop)
	<-stopped
	if b, _ := os.ReadFile(dev); string(b) != "V" {
		t.Fatalf("got %q, want V", b)
	}
}

// The real radio loop on a pseudo terminal: silence keeps it alive, a frame
// handler that hangs does not.
func TestRadioIdle(t *testing.T) {
	ptm, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no pseudo terminals here:", err)
	}
	defer ptm.Close()
	var n, unlock int32
	syscall.Syscall(syscall.SYS_IOCTL, ptm.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n)))
	syscall.Syscall(syscall.SYS_IOCTL, ptm.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock)))
	r, err := OpenRadio(fmt.Sprintf("/dev/pts/%d", n), func(string, ...any) {})
	if err != nil {
		t.Skip("cannot open pseudo terminal:", err)
	}
	got, hang := make(chan struct{}), make(chan struct{})
	defer close(hang)
	go r.Run(func([]byte) { close(got); <-hang })
	time.Sleep(time.Second)
	if d := r.Idle(); d > 500*time.Millisecond {
		t.Fatalf("silence counted as a stall: %v", d)
	}
	ptm.Write(withCRC(mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")))
	<-got
	time.Sleep(time.Second)
	if d := r.Idle(); d < 900*time.Millisecond {
		t.Fatalf("a hanging handler was not noticed: %v", d)
	}
}

func tsFrame(version byte, t time.Time) []byte {
	p := mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 80 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24")
	p[20] = version
	putClock(p[15:], t)
	p[35] = 0 // as broadcast: without the mark
	return p
}

func TestPanelClock(t *testing.T) {
	// Captured 2026-10-08 14:41:49; the I-167 was 56 s ahead.
	p := mustHex("14 ff 3c 1a ff 17 00 00 00 00 00 00 00 0e 1c 80 00 00 00 31 21 02 72 00 01 00 00 00 00 00 00 0d 53 43 aa 00 2d 00 00 00 24 00 24")
	got, ok := panelClock(p[15:43])
	if !ok || got.Format(clockLayout) != "2026-10-08T14:42:45" {
		t.Fatalf("clock = %v %v", got, ok)
	}
	if enc := tsFrame(0x21, got); !bytes.Equal(enc, p) {
		t.Fatalf("round trip\n got % x\nwant % x", enc, p)
	}
	p[31], p[32] = 0, 0
	if _, ok := panelClock(p[15:43]); ok {
		t.Fatal("month 0 accepted")
	}
}

func TestSetClock(t *testing.T) {
	fr := &fakeRadio{}
	var pubs []string
	c := NewController(fr, t.Logf, func(typ string, d any) { pubs = append(pubs, string(encode(typ, d))) }, time.Hour)
	c.nextSystem = time.Now().Add(time.Hour)
	name := mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00")
	query := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")
	var res []error
	done := func(err error) { res = append(res, err) }
	old := time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)
	want := time.Date(2026, 12, 28, 10, 30, 15, 0, time.UTC)

	// Uponor's firmware: refused, nothing flagged or sent.
	c.Handle(tsFrame(0x21, old))
	c.SetClock("2026-12-28T10:30:15", done)
	c.Handle(name)
	if len(res) != 1 || res[0] == nil || c.clockWrite != nil || fr.sent[len(fr.sent)-1][11] != 0 {
		t.Fatalf("accepted on Uponor's firmware: %v", res)
	}
	if !strings.Contains(strings.Join(pubs, ""), `"time":"2026-12-28T10:20:00"`) {
		t.Fatalf("clock not published: %v", pubs)
	}
	res = nil

	c.Handle(tsFrame(clockFirmware, old))
	if !c.system.ClockSettable {
		t.Fatal("not settable")
	}
	for _, bad := range []string{"", "2025-01-01T00:00:00", "2026-13-01T00:00:00"} {
		c.SetClock(bad, done)
	}
	if len(res) != 3 || res[0] == nil || res[1] == nil || res[2] == nil {
		t.Fatalf("bad times accepted: %v", res)
	}
	res = nil

	c.SetClock("2026-12-28T10:30:15", done)
	c.Handle(name)
	if ack := fr.sent[len(fr.sent)-1]; ack[11] != 0x80 || ack[12] != 0 {
		t.Fatalf("ack = % X", ack)
	}
	c.Handle(query)
	got := fr.sent[len(fr.sent)-1]
	exp := tsFrame(clockFirmware, want)[15:43]
	exp[20] = clockMark
	if len(got) != 43 || !bytes.Equal(got[11:39], exp) {
		t.Fatalf("reply\n got % x\nwant % x", got[11:39], exp)
	}
	// An echo right after sending does not confirm; a running clock later does.
	c.Handle(tsFrame(clockFirmware, want))
	if len(res) != 0 {
		t.Fatal("confirmed by an echo")
	}
	c.clockWrite.sentAt = c.clockWrite.sentAt.Add(-16 * time.Second)
	c.clockWrite.created = c.clockWrite.created.Add(-16 * time.Second)
	c.Handle(tsFrame(clockFirmware, want)) // standing still
	if len(res) != 0 {
		t.Fatal("confirmed by a clock that stands still")
	}
	c.Handle(tsFrame(clockFirmware, want.Add(17*time.Second)))
	if len(res) != 1 || res[0] != nil || c.clockWrite != nil {
		t.Fatalf("not confirmed: %v", res)
	}
	res = nil

	// The I-167 goes back to Uponor's firmware while a change is waiting.
	c.SetClock("2026-12-28T10:30:15", done)
	c.Handle(tsFrame(0x21, old))
	n := len(fr.sent)
	c.Handle(query)
	if len(fr.sent) != n || len(res) != 1 || res[0] == nil {
		t.Fatalf("mark sent to Uponor's firmware: %v", res)
	}
	res = nil

	c.Handle(tsFrame(clockFirmware, old))
	c.SetClock("2026-12-28T10:30:15", done)
	c.clockWrite.created = time.Now().Add(-3 * time.Minute)
	c.clockTick(time.Now())
	if len(res) != 1 || res[0] == nil || c.clockWrite != nil {
		t.Fatalf("no timeout: %v", res)
	}
}

func TestEcoWriteCarriesNoClockMark(t *testing.T) {
	fr := &fakeRadio{}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.Handle(tsFrame(clockFirmware, time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)))
	c.SetEcoMode(true, func(error) {})
	c.Handle(mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E"))
	if got := fr.sent[len(fr.sent)-1]; got[31] != 0 || got[11]&0x08 == 0 {
		t.Fatalf("reply % X", got)
	}
}

func TestSystemSettings(t *testing.T) {
	var pubs []string
	c := NewController(&fakeRadio{}, t.Logf, func(typ string, d any) {
		if typ == "system" {
			pubs = append(pubs, string(encode(typ, d)))
		}
	}, time.Hour)
	at := time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)
	for i, tc := range []struct {
		low          byte
		auto, supply bool
	}{{0x00, false, false}, {0x08, true, false}, {0x04, false, true}, {0x0C, true, true}} {
		p := tsFrame(0x21, at)
		p[16] = tc.low
		c.Handle(p)
		c.Handle(p) // unchanged: published once
		if *c.system.Autobalance != tc.auto || *c.system.SupplyDiagnostic != tc.supply || *c.system.EcoMode {
			t.Fatalf("%02X: autobalance %v, supply diagnostic %v", tc.low, *c.system.Autobalance, *c.system.SupplyDiagnostic)
		}
		if len(pubs) != i+1 {
			t.Fatalf("%02X: %d system messages", tc.low, len(pubs))
		}
	}
	if !strings.Contains(pubs[3], `"autobalance":true,"supply_diagnostic":true`) {
		t.Fatalf("message = %s", pubs[3])
	}
}

func TestSystemSettingWrite(t *testing.T) {
	fr := &fakeRadio{}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.nextSystem = time.Now().Add(time.Hour)
	name := mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00")
	query := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")
	at := time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC)
	ts := func(hi, lo byte) []byte {
		p := tsFrame(0x21, at)
		p[15], p[16] = hi, lo
		return p
	}
	var res []error
	done := func(err error) { res = append(res, err) }
	last := func() []byte { return fr.sent[len(fr.sent)-1] }

	c.SetSystemSetting(settingAutobalance, true, done)
	if len(res) != 1 || res[0] == nil {
		t.Fatal("must refuse before the I-167 has been heard")
	}
	res = nil

	// ECO and supply diagnostic on: only autobalance may change.
	c.Handle(ts(0x88, 0x04))
	c.SetSystemSetting(settingSupplyDiagnostic, true, done)
	if len(res) != 1 || res[0] != nil {
		t.Fatalf("already on: %v", res)
	}
	res = nil
	c.SetSystemSetting(settingAutobalance, true, done)
	c.Handle(name)
	if a := last(); a[11] != 0x80 || a[12] != 0 {
		t.Fatalf("ack % X", a)
	}
	c.Handle(query)
	want := append(append(mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E"), ts(0x88, 0x0C)[15:43]...), 0, 0, 0, 0)
	if !bytes.Equal(last(), want) {
		t.Fatalf("reply\n got % x\nwant % x", last(), want)
	}
	c.Handle(name)
	if last()[11] != 0 {
		t.Fatal("flagged again while waiting for the confirmation")
	}
	c.Handle(ts(0x88, 0x04)) // not changed yet
	if len(res) != 0 {
		t.Fatal("confirmed too early")
	}
	c.Handle(ts(0x88, 0x0C))
	if len(res) != 1 || res[0] != nil || len(c.settingWrites) != 0 || !*c.system.Autobalance {
		t.Fatalf("not confirmed: %v", res)
	}
	res = nil

	// Two settings and ECO mode at once go in one answer.
	c.SetSystemSetting(settingAutobalance, false, done)
	c.SetSystemSetting(settingSupplyDiagnostic, false, done)
	c.SetEcoMode(false, done)
	c.Handle(query)
	if g := last(); g[11] != 0x80 || g[12] != 0x00 || g[31] != 0 {
		t.Fatalf("combined % X", g)
	}
	c.Handle(ts(0x80, 0x00))
	if len(res) != 3 || res[0] != nil || res[1] != nil || res[2] != nil {
		t.Fatalf("combined not confirmed: %v", res)
	}
	res = nil

	// A setpoint for a room is not affected, and ECO alone keeps the settings.
	c.Handle(ts(0x80, 0x0C))
	c.SetEcoMode(true, done)
	c.Handle(query)
	if g := last(); g[11] != 0x88 || g[12] != 0x0C {
		t.Fatalf("ECO changed the settings: % X", g)
	}
	c.Handle(ts(0x88, 0x0C))
	res = nil

	// Opposite change replaces, repeat waits, silence times out.
	c.SetSystemSetting(settingAutobalance, false, done)
	c.SetSystemSetting(settingAutobalance, false, done)
	if len(res) != 0 || len(c.settingWrites[tsAutobalanceBit].dones) != 2 {
		t.Fatalf("repeat: %v", res)
	}
	c.settingWrites[tsAutobalanceBit].created = time.Now().Add(-3 * time.Minute)
	c.settingsTick(time.Now())
	if len(res) != 2 || res[0] == nil || res[1] == nil || len(c.settingWrites) != 0 {
		t.Fatalf("timeout: %v", res)
	}
	n := len(fr.sent)
	c.Handle(query)
	if len(fr.sent) != n {
		t.Fatal("answered without a pending change")
	}
}

func TestSystemSettingChangedMindAfterSend(t *testing.T) {
	fr := &fakeRadio{}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	query := mustHex("14 FF 3C 1A 1F 85 00 00 00 00 0E")
	off := tsFrame(0x21, time.Date(2026, 12, 28, 10, 20, 0, 0, time.UTC))
	c.Handle(off)
	var on1, off1 []error
	c.SetSystemSetting(settingAutobalance, true, func(e error) { on1 = append(on1, e) })
	c.Handle(query)
	c.SetSystemSetting(settingAutobalance, false, func(e error) { off1 = append(off1, e) })
	if len(on1) != 1 || on1[0] == nil || len(off1) != 0 {
		t.Fatalf("on %v, off %v", on1, off1)
	}
	c.Handle(query)
	if g := fr.sent[len(fr.sent)-1]; g[12] != 0 {
		t.Fatalf("off not sent: % X", g)
	}
	c.Handle(off)
	if len(off1) != 1 || off1[0] != nil {
		t.Fatalf("off not confirmed: %v", off1)
	}
}

func TestRoomSettingWrites(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	rec := append([]byte{}, fr.records[0x4A]...)
	rec[25], rec[26] = 0x00, 0x24 // ECO offset 2.0
	c.Handle(rec)
	c.nextSystem = time.Now().Add(time.Hour)
	name := mustHex("14 FF 3C 1A 1F 80 1D 00 00 00 00 11 00 00 00 00 4B 6C E4 64 76 E5 72 64 00 03 14 03 02 00 00 41 28 12 CE 00")
	query := mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08")
	head := func(r35lo, comfort string, sp string) []byte {
		return mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 88 " + r35lo + " " + comfort + " 64 02 4E 03 02 02 A8 03 14 " + sp + " 00 00")
	}
	reply := func(r35lo, comfort string, sp string) []byte {
		return mustHex("14 FF 3C 1A 1F 85 01 00 4A 00 08 88 " + r35lo + " " + comfort + " 64 02 4E 03 02 02 A8 03 14 " + sp + " 00 24 00 00 00 00")
	}
	last := func() []byte { return fr.sent[len(fr.sent)-1] }
	c.Handle(head("00", "00", "03 02")) // 25.0
	r := c.rooms[0x4A]
	if r.ComfortSetting == nil || *r.ComfortSetting != 0 || *r.Bypass {
		t.Fatalf("comfort %v bypass %v", r.ComfortSetting, *r.Bypass)
	}

	var res []error
	done := func(e error) { res = append(res, e) }
	for _, v := range []int{-1, 1, 4, 13, 300} {
		c.SetRoomSetting("4a", roomComfort, v, done)
	}
	c.SetRoomSetting("4a", roomBypass, 2, done)
	c.SetRoomSetting("99", roomBypass, 1, done)
	if len(res) != 7 || len(c.roomWrites) != 0 {
		t.Fatalf("invalid values: %v", res)
	}
	for _, e := range res {
		if e == nil {
			t.Fatal("invalid value accepted")
		}
	}
	res = nil

	// Only the bypass bit changes; setpoint and ECO offset are sent back.
	c.SetRoomSetting("4a", roomBypass, 1, done)
	c.Handle(name)
	if last()[11] != 0x92 || last()[12] != 0 {
		t.Fatalf("ack % X", last())
	}
	c.Handle(query)
	if want := reply("01", "00", "03 02"); !bytes.Equal(last(), want) {
		t.Fatalf("bypass\n got % X\nwant % X", last(), want)
	}
	c.Handle(name)
	if last()[11] != 0 {
		t.Fatal("flagged again")
	}

	// A setpoint sent before the confirmation must not undo the bypass.
	var sp error = errors.New("not called")
	c.SetSetpoint("4a", 24.5, func(e error) { sp = e })
	c.Handle(query)
	if want := reply("01", "00", "02 F9"); !bytes.Equal(last(), want) {
		t.Fatalf("with setpoint\n got % X\nwant % X", last(), want)
	}
	if len(res) != 0 {
		t.Fatal("confirmed too early")
	}
	c.Handle(head("01", "00", "02 F9"))
	if len(res) != 1 || res[0] != nil || sp != nil || !*r.Bypass || len(c.roomWrites) != 0 {
		t.Fatalf("not confirmed: %v %v", res, sp)
	}
	res = nil

	// Comfort setting: keeps bypass and the new setpoint.
	c.SetRoomSetting("4a", roomComfort, 8, done)
	c.Handle(query)
	if want := reply("01", "08", "02 F9"); !bytes.Equal(last(), want) {
		t.Fatalf("comfort\n got % X\nwant % X", last(), want)
	}
	c.Handle(head("01", "08", "02 F9"))
	if len(res) != 1 || res[0] != nil || *r.ComfortSetting != 8 {
		t.Fatalf("comfort: %v %d", res, *r.ComfortSetting)
	}
	res = nil

	// Nothing pending: no answer. Silence: times out.
	n := len(fr.sent)
	c.Handle(query)
	if len(fr.sent) != n {
		t.Fatal("answered without a pending change")
	}
	c.SetRoomSetting("4a", roomComfort, 0, done)
	c.roomWrites[roomSettingKey{0x4A, roomComfort}].created = time.Now().Add(-3 * time.Minute)
	c.roomSettingsTick(time.Now())
	if len(res) != 1 || res[0] == nil || len(c.roomWrites) != 0 {
		t.Fatalf("timeout: %v", res)
	}
}

func TestBypassLimit(t *testing.T) {
	c := NewController(&fakeRadio{}, t.Logf, func(string, any) {}, time.Hour)
	add := func(ch, addr byte, name string, bypass byte) {
		c.names[ch], c.chanAddr[ch] = name, addr
		sp, off := uint16(0x0302), uint16(0)
		b := make([]byte, 12)
		b[1] = bypass
		c.rooms[addr] = &Room{ID: fmt.Sprintf("%02x", addr), Channel: int(ch), Name: name, addr: addr, block: b, setpointRaw: &sp, ecoOffset: &off}
	}
	add(0x11, 0x35, "Kats badrum", 1)
	add(0x12, 0x4A, "Pelles badrum", 1)
	add(0x13, 0x5F, "Lounge", 0)
	add(0x14, 0x74, "Kontor", 0)
	add(0x21, 0x85, "Annex", 0) // on another controller
	try := func(id string, v int) (err error, called bool) {
		c.SetRoomSetting(id, roomBypass, v, func(e error) { err, called = e, true })
		return
	}
	err, _ := try("5f", 1)
	if err == nil || !strings.Contains(err.Error(), "Kats badrum and Pelles badrum") {
		t.Fatalf("third room: %v", err)
	}
	if err, called := try("85", 1); called {
		t.Fatalf("other controller refused: %v", err)
	}
	// Turning one off counts only once it is confirmed.
	if err, called := try("35", 0); called {
		t.Fatalf("off refused: %v", err)
	}
	if err, _ := try("5f", 1); err == nil {
		t.Fatal("third room accepted while the first is still on")
	}
	c.roomWrites[roomSettingKey{0x35, roomBypass}].sentAt = time.Now()
	c.setBlock(c.rooms[0x35], make([]byte, 12))
	if err, called := try("5f", 1); called {
		t.Fatalf("refused with one room on: %v", err)
	}
	// A queued one counts too.
	if err, _ := try("74", 1); err == nil || !strings.Contains(err.Error(), "Lounge") {
		t.Fatalf("queued room not counted: %v", err)
	}
	// The last one may be turned off.
	if err, called := try("4a", 0); called {
		t.Fatalf("last one refused: %v", err)
	}
	// A room not heard yet might have bypass; a name without a thermostat does not count.
	d := NewController(&fakeRadio{}, t.Logf, func(string, any) {}, time.Hour)
	c = d
	add(0x11, 0x35, "A", 0)
	c.names[0x12] = "B"
	if err, _ := try("35", 1); err == nil {
		t.Fatal("accepted before all rooms were heard")
	}
	c.recordTries[0x12] = maxFirstTries
	if err, called := try("35", 1); called {
		t.Fatalf("a name without a thermostat blocks: %v", err)
	}
}

func TestRemoteControl(t *testing.T) {
	fr := &fakeRadio{records: loadRecords(t)}
	c := NewController(fr, t.Logf, func(string, any) {}, time.Hour)
	c.names[0x12] = "K-E-V"
	c.Handle(fr.records[0x4A])
	r := c.rooms[0x4A]
	if r.RemoteControl == nil || !*r.RemoteControl {
		t.Fatalf("remote control = %v, want on (register 35 is 8800)", r.RemoteControl)
	}
	head := func(r35hi string) []byte {
		return mustHex("14 FF 3C 1A 01 17 00 52 00 0B 00 4A 00 08 10 " + r35hi + " 00 00 64 02 4E 03 02 02 A8 03 14 03 02 00 00")
	}
	var got error
	c.Handle(head("80"))
	c.SetSetpoint("4a", 24.5, func(e error) { got = e })
	if *r.RemoteControl || got == nil || !strings.Contains(got.Error(), "K-E-V") || len(c.writes) != 0 {
		t.Fatalf("remote %v err %v", *r.RemoteControl, got)
	}
	// Other settings are not affected.
	c.SetRoomSetting("4a", roomComfort, 5, func(e error) { t.Fatalf("comfort setting: %v", e) })
	c.Handle(head("88"))
	c.SetSetpoint("4a", 24.5, func(e error) { t.Fatalf("setpoint: %v", e) })
	if !*r.RemoteControl || len(c.writes) != 1 {
		t.Fatal("setpoint refused with remote control on")
	}
}

func TestSupplyDiagnosticResult(t *testing.T) {
	var last string
	n := 0
	c := NewController(&fakeRadio{}, t.Logf, func(typ string, d any) {
		if typ == "system" {
			last = string(encode(typ, d))
			n++
		}
	}, time.Hour)
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ts := func(low byte) {
		p := tsFrame(0x21, at)
		p[16] = low
		c.Handle(p)
	}
	// a real system record; its status register is 0061
	rec := func(status string) {
		c.Handle(mustHex("14ff3c1a1f86010022001300310000ffff00050000012323fb" + status + "000002c7000001e60000000000000000000101000000"))
	}
	// the X-165's own frame: registers 26-34 (hex) from byte 7
	frame := func(status string) {
		c.Handle(mustHex("14ff3c1a01171e" + "0000012323fb" + status + "000002c7000001e6" + "0000000000000000000000000000"))
	}
	want := func(step, high, low string) {
		t.Helper()
		if !strings.Contains(last, `"supply_temp_high":`+high+`,"supply_temp_low":`+low) {
			t.Fatalf("%s: %s", step, last)
		}
	}
	rec("0065")
	want("setting not heard yet", "null", "null")
	ts(0x00)
	want("check off", "null", "null")
	ts(0x04)
	want("check on", "false", "true")
	k := n
	ts(0x04)
	rec("0065")
	if n != k {
		t.Fatal("published without a change")
	}
	frame("4061")
	want("other bits", "false", "false")
	if *c.system.AverageTemperature != 21.7 {
		t.Fatalf("frame misaligned: average %v", *c.system.AverageTemperature)
	}
	frame("0063")
	want("high", "true", "false")
	frame("1063")
	want("cooling", "null", "null")
	frame("0063")
	ts(0x00)
	want("switched off", "null", "null")
}
