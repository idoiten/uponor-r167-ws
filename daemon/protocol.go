package main

import (
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Frame layout (payload, CRC already stripped), all frames start with
// the system id 14 FF 3C 1A:
//
//   [4] [5]
//   1F  80  len 36  I-167 -> R-167 "name frame": channel at [11], name from [16]
//   1F  86  len 49  I-167 -> R-167 record: [6]=01, address at [8]
//                   room: min [15], max [17], setpoint [23], temp [33], bitmask last 2
//                   system (address 0x22): status [25], average indoor [29], outdoor [33]
//   01  17  len 31  controller room header: room code [7], address [11],
//                   min [19], max [21], setpoint [27]
//   01  17  len 29  controller room data: temp [13], bitmask last 2 (no address!)
//   01  17  len 37  controller system data: status [13], average indoor [17], outdoor [21]
//
//   1F  85  len 11  I-167 -> R-167: "send your change for address [8]" (see writes.go)
//
// Bypass is bit 0x01 of byte [16] in the room header and of byte [12]
// in the record (matches the rooms with bypass enabled on the I-167).
//
// The room-in-demand ("heating") flag is bit 0x40 of byte [8] in the
// data frame and of byte [28] in the record.
//
// Temperatures are 0.1 °F as a signed 16-bit big-endian value.
//
// The R-167 answers every name frame with
//   14 FF 3C 1A 1F 80 08 00 00 00 00 00 RQ 00 00
// where RQ = 0x80|channel asks the I-167 to send that channel's record
// (0x90 = system record), and answers every record with
//   14 FF 3C 1A 1F 86 01 00 00 00 00

var systemID = []byte{0x14, 0xFF, 0x3C, 0x1A}

const systemRecordAddr = 0x22

func tempC(b []byte, i int) float64 {
	return rawToC(int16(uint16(b[i])<<8 | uint16(b[i+1])))
}

// rawToC converts the system's 0.1 °F encoding to °C with one decimal,
// truncated toward zero like the I-167 display does (73.0 °F = 22.78 °C
// shows as 22.7). Integer arithmetic, so float error cannot move a value
// across a tenth. Setpoints in half degrees are exact either way.
func rawToC(raw int16) float64 {
	tenths := (int(raw) - 320) * 5 / 9 // Go division truncates toward zero
	return float64(tenths) / 10
}

func u16(b []byte, i int) uint16 { return uint16(b[i])<<8 | uint16(b[i+1]) }

func latin1(b []byte) string {
	r := make([]rune, 0, len(b))
	for _, x := range b {
		if x == 0 {
			break
		}
		r = append(r, rune(x))
	}
	return string(r)
}

type Room struct {
	ID          string   `json:"id"` // controller address, hex
	Channel     int      `json:"channel"`
	Name        string   `json:"name"`
	Temperature *float64 `json:"temperature"`
	Setpoint    *float64 `json:"setpoint"`
	Min         *float64 `json:"min"`
	Max         *float64 `json:"max"`
	Bitmask     string   `json:"bitmask"`
	Heating     *bool    `json:"heating"`
	Bypass      *bool    `json:"bypass"`
	// RadioAlarm is set when the controller has lost contact with the
	// room's thermostat (I-167: "Term. saknas"), about an hour after the
	// thermostat went silent. Register 3E bit 0x0020.
	RadioAlarm *bool `json:"radio_alarm"`
	// BatteryAlarm (3E 0x0040) and TechnicalAlarm (3E 0x0003), bit
	// positions from the register map in Uponor's own gateway software.
	BatteryAlarm   *bool `json:"battery_alarm"`
	TechnicalAlarm *bool `json:"technical_alarm"`
	// EcoActive: the room is running ECO (3D 0x0008), e.g. the system is
	// set to Away on the I-167. EcoAllowed: the switch on the back of the
	// thermostat is on Comfort/ECO (3F 0x0008); on Comfort the room never
	// goes to ECO.
	EcoActive  *bool `json:"eco_active"`
	EcoAllowed *bool `json:"eco_allowed"`
	// EcoOffset is how much lower the room's setpoint is while it runs
	// ECO, in °C (register 3C, "ECO justering" on the I-167). Setpoint is
	// always the comfort setpoint; the I-167 shows Setpoint − EcoOffset
	// while the room runs ECO.
	EcoOffset *float64 `json:"eco_offset"`
	// ComfortSetting ("Komfortinställning") keeps some heat in the floor
	// while the room itself needs none: 5-12 %, 0 when inactive.
	ComfortSetting *int `json:"comfort_setting"`
	// RemoteControl ("Fjärrstyra termostat", "Thermostat override?" on the
	// I-167, register 35 bit 0x0800): the setpoint may be changed from the
	// I-167 and the R-167. Without it the I-167 does not pass changes on.
	RemoteControl *bool `json:"remote_control"`
	// Raw controller registers, hex: 3D status (heating demand, limits,
	// ECO), 3E alarms (technical, tamper, RF, battery, RH sensor),
	// 3F thermostat type / regulation mode, plus 35, the room settings
	// set on the I-167 (0x0001 bypass, 0x0800 remote control allowed,
	// 0x8000 cooling allowed). See the README for the full bit map.
	Registers  map[string]string `json:"registers"`
	LastUpdate string            `json:"last_update"`

	addr    byte
	bitmask uint16
	block   []byte // 12 settings bytes echoed back when writing a setpoint
	// ecoOffset is register 3C (ECO offset, 0.1 °F) from the room's record.
	// It follows the setpoint in a write, so it must be known first or the
	// write would reset the room's ECO offset.
	ecoOffset *uint16
	// setpoint as last reported (0.1 °F), sent back with other changes
	setpointRaw *uint16
	// setpoint we just wrote ourselves, so its echo is not logged as external
	ownSetpoint *float64
	published   time.Time
}

type System struct {
	OutdoorTemperature *float64 `json:"outdoor_temperature"`
	AverageTemperature *float64 `json:"average_temperature"`
	// EcoMode is Home/Away on the I-167 (Away = ECO for every room whose
	// thermostat switch allows it): bit 11 (0x0800) of the I-167's first
	// system register, broadcast in its FF 17 frame about every 8 s.
	EcoMode *bool `json:"eco_mode"`
	// Autobalance and SupplyDiagnostic are the settings of those names on
	// the I-167 (its main settings menu), in the same register as EcoMode.
	Autobalance      *bool `json:"autobalance"`
	SupplyDiagnostic *bool `json:"supply_diagnostic"`
	// SupplyTempHigh and SupplyTempLow are the results of the supply
	// diagnostic; nil while the controller does not check (see supply.go).
	SupplyTempHigh *bool `json:"supply_temp_high"`
	SupplyTempLow  *bool `json:"supply_temp_low"`
	// ClockSettable: the I-167 runs the modified firmware (see clock.go).
	ClockSettable bool `json:"clock_settable"`
}

type Status struct {
	Version   string `json:"version"`
	RadioOK   bool   `json:"radio_ok"`
	LastFrame string `json:"last_frame"`
	Frames    int    `json:"frames"`
	Records   int    `json:"records"`
	Rejected  int    `json:"rejected_data_frames"`
}

type Snapshot struct {
	Status Status  `json:"status"`
	System System  `json:"system"`
	Device Device  `json:"device"`
	Rooms  []*Room `json:"rooms"`
}

type Controller struct {
	mu    sync.Mutex
	radio Transport
	log   func(string, ...any)
	pub   func(msgType string, data any)

	requestInterval time.Duration

	names     map[byte]string // channel -> name
	chanAddr  map[byte]byte   // channel -> address (learned from records)
	rooms     map[byte]*Room  // address -> room
	system    System
	device    Device
	lastFrame time.Time
	frames    int
	records   int
	rejected  int

	// last controller room header, for pairing with the next data frame
	hdrAddr byte
	hdrAt   time.Time

	// request scheduling
	queue       []byte
	pendingCh   byte
	pendingAt   time.Time
	lastRequest time.Time
	nextSystem  time.Time
	recordTries map[byte]int // requests for channels that never sent a record

	// setpoint writes waiting to be sent or confirmed, by room address
	writes map[byte]*pendingWrite
	// last FF 17 payload bytes [15:43], echoed back when ECO mode changes
	tsRegs []byte
	// the X-165's status register (see supply.go), nil until heard
	ctrlStatus *uint16
	// pending ECO mode (Home/Away) change
	ecoWrite *pendingEco
	// pending changes of room settings
	roomWrites map[roomSettingKey]*pendingRoomSetting
	// pending changes of settings in the I-167's first register, by bit
	settingWrites map[uint16]*pendingSetting
	// pending change of the I-167's clock
	clockWrite *pendingClock
	// watch logging of undecoded frames
	watched     map[string]string
	watchWindow time.Time
	watchLines  int

	// writes that timed out recently, so a late confirmation is still
	// recognised as ours
	lateWrites map[byte]lateWrite
}

func NewController(radio Transport, logf func(string, ...any), pub func(string, any), reqInterval time.Duration) *Controller {
	return &Controller{
		radio:           radio,
		log:             logf,
		pub:             pub,
		requestInterval: reqInterval,
		names:           map[byte]string{},
		recordTries:     map[byte]int{},
		chanAddr:        map[byte]byte{},
		rooms:           map[byte]*Room{},
		writes:          map[byte]*pendingWrite{},
		settingWrites:   map[uint16]*pendingSetting{},
		roomWrites:      map[roomSettingKey]*pendingRoomSetting{},
		lateWrites:      map[byte]lateWrite{},
	}
}

func ptr(v float64) *float64 { return &v }

func same(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Handle processes one received payload.
func (c *Controller) Handle(p []byte) {
	if len(p) < 7 || string(p[:4]) != string(systemID) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	wasOK := c.radioOK(now)
	c.lastFrame = now
	c.frames++
	if !wasOK {
		c.pub("status", c.statusLocked(now))
	}

	switch {
	case p[4] == 0x1F && p[5] == 0x80 && len(p) == 36:
		c.watch(fmt.Sprintf("name frame ch %02X", p[11]), p[6:16], now)
		c.onNameFrame(p, now)
	case p[4] == 0x1F && p[5] == 0x86 && len(p) == 49 && p[6] == 0x01:
		c.onRecord(p, now)
	case p[4] == 0x1F && p[5] == 0x85 && len(p) == 11 && p[6] == 0x01:
		c.onWriteQuery(p, now)
	case p[4] == 0x1F && p[5] == 0x85 && len(p) == 11 && p[6] == 0x00:
		c.onSystemWriteQuery(p, now)
	case p[4] == 0x01 && p[5] == 0x17 && len(p) == 31 && p[6] == 0x00:
		c.hdrAddr, c.hdrAt = p[11], now
		bypassChanged := false
		if r := c.rooms[p[11]]; r != nil {
			bypassChanged = c.setBlock(r, p[15:27])
			if setFlag(&r.Bypass, p[16]&0x01 != 0) {
				bypassChanged = true
			}
			if c.setSettings(r) {
				bypassChanged = true
			}
		}
		c.confirmWrite(p[11], u16(p, 27))
		c.updateRoom(p[11], nil, ptr(tempC(p, 27)), ptr(tempC(p, 19)), ptr(tempC(p, 21)), bypassChanged, now)
		setSetpointRaw(c.rooms[p[11]], p, 27)
	case p[4] == 0x01 && p[5] == 0x17 && len(p) == 29 && p[6] == 0x16:
		c.onData(p, now)
	case p[4] == 0xFF && p[5] == 0x17 && len(p) == 43 && p[6] == 0x00:
		// I-167 system registers. Bytes 31-35 are a running clock, left
		// out of the watch log.
		c.watch("I-167 system frame", append(append([]byte{}, p[6:31]...), p[36:]...), now)
		c.onTouchScreen(p, now)
	case p[4] == 0x01 && p[5] == 0x17 && len(p) == 37 && p[6] == 0x1E:
		c.watch("system frame", p[6:], now)
		c.onControllerStatus(u16(p, 13))
		c.updateSystem(ptr(tempC(p, 17)), ptr(tempC(p, 21)))
	default:
		c.watch(fmt.Sprintf("unknown frame %02X %02X len %d [6]=%02X", p[4], p[5], len(p), p[6]), p, now)
	}
}

// watch logs frames uhomed does not (fully) decode whenever their content
// changes, so commands such as Home/Away on the I-167 can be found by
// toggling them. Rate limited to watchBurst lines per minute.
const watchBurst = 30

func (c *Controller) watch(key string, data []byte, now time.Time) {
	if c.watched == nil {
		c.watched = map[string]string{}
	}
	h := hex.EncodeToString(data)
	old, seen := c.watched[key]
	if seen && old == h {
		return
	}
	c.watched[key] = h
	if now.Sub(c.watchWindow) > time.Minute {
		c.watchWindow, c.watchLines = now, 0
	}
	if c.watchLines >= watchBurst {
		return
	}
	c.watchLines++
	if seen {
		c.log("watch %s: %s (was %s)", key, h, old)
	} else {
		c.log("watch %s: %s", key, h)
	}
}

func (c *Controller) onNameFrame(p []byte, now time.Time) {
	ch := p[11]
	if ch != 0 {
		name := latin1(p[16:])
		if name != "" && c.names[ch] != name {
			c.names[ch] = name
			c.log("channel 0x%02X name %q", ch, name)
			if a, ok := c.chanAddr[ch]; ok {
				if r := c.rooms[a]; r != nil {
					r.Name = name
					c.pub("room", r)
				}
			}
		}
	}
	if c.ecoWrite != nil {
		c.ecoWrite.names++
	}
	// A pending setpoint change takes priority; never combine it with a
	// record request in the same acknowledgement.
	wf := c.writeFlag(now)
	rq := byte(0)
	if wf == 0 {
		rq = c.nextRequest(now)
	}
	if err := c.radio.Send([]byte{0x14, 0xFF, 0x3C, 0x1A, 0x1F, 0x80, 0x08, 0, 0, 0, 0, wf, rq, 0, 0}); err != nil {
		c.log("TX ack failed: %v", err)
	}
	if rq != 0 {
		c.log("requested record 0x%02X", rq)
	}
}

// maxFirstTries is how often a room without a record is asked for ahead of
// the others.
const maxFirstTries = 3

// nextRequest decides whether this acknowledgement should also ask for
// a record, and which one.
func (c *Controller) nextRequest(now time.Time) byte {
	if c.pendingCh != 0 && now.Sub(c.pendingAt) < 12*time.Second {
		return 0 // still waiting for an answer
	}
	c.pendingCh = 0
	if now.Sub(c.lastRequest) < c.requestInterval {
		return 0
	}
	if now.After(c.nextSystem) {
		c.nextSystem = now.Add(5 * time.Minute)
		c.lastRequest, c.pendingAt, c.pendingCh = now, now, 0x10
		return 0x90
	}
	// Rooms we have never received a record for go first, but only for a
	// few tries: after that they take turns with the others, so a channel
	// that never answers (a removed thermostat) cannot starve the rest.
	var ch byte
	for k := range c.names {
		if _, ok := c.chanAddr[k]; ok || c.recordTries[k] >= maxFirstTries {
			continue
		}
		if ch == 0 || c.recordTries[k] < c.recordTries[ch] || c.recordTries[k] == c.recordTries[ch] && k < ch {
			ch = k
		}
	}
	if ch != 0 {
		c.recordTries[ch]++
	} else {
		if len(c.queue) == 0 {
			for k := range c.names {
				c.queue = append(c.queue, k)
			}
			sort.Slice(c.queue, func(i, j int) bool { return c.queue[i] < c.queue[j] })
		}
		if len(c.queue) == 0 {
			return 0
		}
		ch = c.queue[0]
		c.queue = c.queue[1:]
	}
	c.lastRequest, c.pendingAt, c.pendingCh = now, now, ch
	return 0x80 | ch
}

func (c *Controller) onRecord(p []byte, now time.Time) {
	if err := c.radio.Send([]byte{0x14, 0xFF, 0x3C, 0x1A, 0x1F, 0x86, 0x01, 0x00, 0x00, 0x00, 0x00}); err != nil {
		c.log("TX record ack failed: %v", err)
	}
	c.records++
	addr := p[8]
	if addr == systemRecordAddr {
		c.watch("system record", p[6:], now)
		if c.pendingCh == 0x10 {
			c.pendingCh = 0
		}
		c.onControllerStatus(u16(p, 25))
		c.updateSystem(ptr(tempC(p, 29)), ptr(tempC(p, 33)))
		return
	}
	// Which channel is this? Room addresses follow channel*21 - 304
	// (room code channel*21 - 296, minus 8), so a record can be matched
	// to its channel without relying on request/response timing.
	ch := byte(0)
	for k, v := range c.chanAddr {
		if v == addr {
			ch = k
		}
	}
	if ch == 0 {
		for k := range c.names {
			if expectedAddr(k) == addr {
				ch = k
				c.chanAddr[ch] = addr
			}
		}
	}
	if c.pendingCh != 0 && c.pendingCh != 0x10 && expectedAddr(c.pendingCh) == addr {
		c.pendingCh = 0
	}
	r := c.rooms[addr]
	if r == nil {
		if ch == 0 {
			c.log("record for unknown address 0x%02X ignored", addr)
			return
		}
		r = &Room{ID: fmt.Sprintf("%02x", addr), addr: addr, Channel: int(ch)}
		c.rooms[addr] = r
		c.log("new room 0x%02X on channel 0x%02X (%s)", addr, ch, c.names[ch])
	}
	bm := u16(p, len(p)-2)
	blockChanged := c.setBlock(r, p[11:23])
	c.confirmWrite(addr, u16(p, 23))
	changed := setHeating(r, p[28]&0x40 != 0) || blockChanged
	if c.setSettings(r) {
		changed = true
	}
	if c.setRegisters(r, u16(p, 27), u16(p, 29), u16(p, 31)) {
		changed = true
	}
	off := u16(p, 25)
	r.ecoOffset = &off
	if eo := ptr(math.Round(float64(off)/1.8) / 10); !same(r.EcoOffset, eo) {
		r.EcoOffset, changed = eo, true
	}
	if c.setRaw(r, "3c", off) {
		changed = true
	}
	if setFlag(&r.Bypass, p[12]&0x01 != 0) {
		changed = true
	}
	if r.bitmask != bm {
		r.bitmask, r.Bitmask, changed = bm, fmt.Sprintf("%04x", bm), true
	}
	if ch != 0 && r.Name != c.names[ch] {
		r.Name, changed = c.names[ch], true
	}
	if c.applyValues(r, ptr(tempC(p, 33)), ptr(tempC(p, 23)), ptr(tempC(p, 15)), ptr(tempC(p, 17)), now) {
		changed = true
	}
	setSetpointRaw(r, p, 23)
	if r.Name != "" {
		c.publishRoom(r, changed, now)
	}
}

func (c *Controller) onData(p []byte, now time.Time) {
	// The data frame has no address. Only accept it if it directly
	// follows a header and its output bitmask matches that room.
	if now.Sub(c.hdrAt) > 2*time.Second {
		c.rejected++
		return
	}
	r := c.rooms[c.hdrAddr]
	bm := u16(p, len(p)-2)
	if r == nil || r.bitmask == 0 || r.bitmask != bm {
		c.rejected++
		return
	}
	c.hdrAt = time.Time{}
	heatingChanged := setHeating(r, p[8]&0x40 != 0)
	regsChanged := c.setRegisters(r, u16(p, 7), u16(p, 9), u16(p, 11))
	changed := c.applyValues(r, ptr(tempC(p, 13)), nil, nil, nil, now) || heatingChanged || regsChanged
	if r.Name != "" {
		c.publishRoom(r, changed, now)
	}
}

func (c *Controller) updateRoom(addr byte, temp, sp, min, max *float64, force bool, now time.Time) {
	r := c.rooms[addr]
	if r == nil {
		return // wait for its record (gives channel, name and bitmask)
	}
	changed := c.applyValues(r, temp, sp, min, max, now) || force
	if r.Name != "" {
		c.publishRoom(r, changed, now)
	}
}

func (c *Controller) applyValues(r *Room, temp, sp, min, max *float64, now time.Time) bool {
	changed := false
	set := func(dst **float64, v *float64, lo, hi float64) {
		if v == nil || *v < lo || *v > hi {
			return
		}
		if !same(*dst, v) {
			*dst = v
			changed = true
		}
	}
	set(&r.Temperature, temp, 0, 50)
	if sp != nil && outsideLimits(r, *sp, min, max) {
		c.log("ignored setpoint %.1f for %s: outside the room's limits", *sp, r.Name)
		sp = nil
	}
	if sp != nil && r.Setpoint != nil && *sp != *r.Setpoint && *sp >= 5 && *sp <= 40 {
		if r.ownSetpoint != nil && *r.ownSetpoint == *sp {
			r.ownSetpoint = nil // our own write, already logged as confirmed
		} else if c.lateConfirm(r.addr, *sp, now) {
			// our write, confirmed after we had given up on it
		} else {
			c.log("setpoint for %s changed from %.1f to %.1f (changed on the system, e.g. I-167 or thermostat)", r.Name, *r.Setpoint, *sp)
		}
	}
	set(&r.Setpoint, sp, 5, 40)
	set(&r.Min, min, 5, 40)
	set(&r.Max, max, 5, 40)
	r.LastUpdate = now.UTC().Format(time.RFC3339)
	return changed
}

// outsideLimits reports a setpoint outside the room's min/max. The limits
// already known for the room are used first, so a frame carrying bogus
// values (seen while the I-167 restarts: 30 °C with a 25 °C maximum)
// cannot vouch for itself; a raised maximum is stored from this frame and
// accepted from the next one.
func outsideLimits(r *Room, sp float64, min, max *float64) bool {
	lo, hi := r.Min, r.Max
	if lo == nil {
		lo = min
	}
	if hi == nil {
		hi = max
	}
	return lo != nil && sp < *lo || hi != nil && sp > *hi
}

// tsEcoModeBit in the I-167's first system register (bytes 15-16 of its
// FF 17 frame): forced ECO, "Away" on the I-167. Confirmed 2026-10-08.
const tsEcoModeBit = 0x0800

// Settings in the same register, found in the I-167's firmware: its menus
// read and write these bits directly.
const (
	tsSupplyDiagnosticBit = 0x0004
	tsAutobalanceBit      = 0x0008
)

func (c *Controller) onTouchScreen(p []byte, now time.Time) {
	reg0 := u16(p, 15)
	c.tsRegs = append(c.tsRegs[:0], p[15:43]...)
	c.confirmEco(reg0&tsEcoModeBit != 0)
	c.confirmSettings(reg0)
	c.onClock(now)
	changed := false
	if s := clockSettable(c.tsRegs); s != c.system.ClockSettable {
		c.system.ClockSettable, changed = s, true
		c.log("clock can be set on this I-167 (firmware %02X.%02X): %v", c.tsRegs[4], c.tsRegs[5], s)
	}
	known := c.system.EcoMode != nil
	if setFlag(&c.system.EcoMode, reg0&tsEcoModeBit != 0) {
		if known {
			c.log("ECO mode (Home/Away on the I-167): %v", *c.system.EcoMode)
		}
		changed = true
	}
	for _, s := range []struct {
		dst **bool
		systemSetting
	}{
		{&c.system.Autobalance, settingAutobalance},
		{&c.system.SupplyDiagnostic, settingSupplyDiagnostic},
	} {
		known := *s.dst != nil
		if setFlag(s.dst, reg0&s.bit != 0) {
			if known {
				c.log("%s on the I-167: %v", s.name, **s.dst)
			}
			changed = true
		}
	}
	if c.updateSupply() {
		changed = true
	}
	if changed {
		c.pub("system", c.system)
	}
}

func (c *Controller) updateSystem(avg, outdoor *float64) {
	changed := false
	if avg != nil && *avg > 0 && *avg < 50 && !same(c.system.AverageTemperature, avg) {
		c.system.AverageTemperature, changed = avg, true
	}
	if outdoor != nil && *outdoor > -50 && *outdoor < 60 && !same(c.system.OutdoorTemperature, outdoor) {
		c.system.OutdoorTemperature, changed = outdoor, true
	}
	if changed {
		s := c.system
		c.pub("system", s)
	}
}

func (c *Controller) radioOK(now time.Time) bool {
	return !c.lastFrame.IsZero() && now.Sub(c.lastFrame) < 60*time.Second
}

func (c *Controller) statusLocked(now time.Time) Status {
	s := Status{Version: version, RadioOK: c.radioOK(now), Frames: c.frames, Records: c.records, Rejected: c.rejected}
	if !c.lastFrame.IsZero() {
		s.LastFrame = c.lastFrame.UTC().Format(time.RFC3339)
	}
	return s
}

// Watch publishes a status message when the radio goes silent, and a
// "stats" message with the current counters every 10 s while frames
// keep arriving. The web page uses "stats" to keep its footer current;
// the HA integration ignores it, so its diagnostic attributes do not
// change (and get recorded) every 10 s.
func (c *Controller) Watch() {
	last, lastFrames := true, -1
	for range time.Tick(10 * time.Second) {
		c.mu.Lock()
		now := time.Now()
		ok := c.radioOK(now)
		if ok != last {
			c.pub("status", c.statusLocked(now))
		}
		last = ok
		c.expireWrites(now)
		c.ecoTick(now)
		c.clockTick(now)
		c.settingsTick(now)
		c.roomSettingsTick(now)
		if c.frames != lastFrames {
			c.pub("stats", c.statusLocked(now))
			lastFrames = c.frames
		}
		c.mu.Unlock()
	}
}

func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Snapshot{Status: c.statusLocked(time.Now()), System: c.system, Device: c.device, Rooms: []*Room{}}
	for _, r := range c.rooms {
		if r.Name != "" {
			cp := *r
			cp.Registers = map[string]string{}
			for k, v := range r.Registers {
				cp.Registers[k] = v
			}
			s.Rooms = append(s.Rooms, &cp)
		}
	}
	sort.Slice(s.Rooms, func(i, j int) bool { return s.Rooms[i].Channel < s.Rooms[j].Channel })
	return s
}

func expectedAddr(ch byte) byte { return byte(int(ch)*21 - 304) }

// setHeating updates the "room in demand" flag; returns true if changed.
func setHeating(r *Room, on bool) bool { return setFlag(&r.Heating, on) }

// setFlag updates an optional boolean; returns true if it changed.
func setFlag(dst **bool, on bool) bool {
	if *dst != nil && **dst == on {
		return false
	}
	*dst = &on
	return true
}

// publishRoom sends a room to clients when it changed, and otherwise at
// least once a minute so "last update" reflects when data last arrived.
func (c *Controller) publishRoom(r *Room, changed bool, now time.Time) {
	if !changed && now.Sub(r.published) < time.Minute {
		return
	}
	r.published = now
	c.pub("room", r)
}

var registerNames = []string{"3d", "3e", "3f"}

// ECO: 3D 0x0008 the room is running ECO, 3F 0x0008 the thermostat's
// Comfort/ECO switch allows it (both confirmed 2026-10-08).
const (
	ecoActiveMask  = 0x0008
	ecoAllowedMask = 0x0008
)

// Alarm bits in register 3E (from VT_REGMAP in Uponor's platform).
const (
	technicalAlarmMask = 0x0003
	radioAlarmMask     = 0x0020 // the controller has lost the thermostat
	batteryAlarmMask   = 0x0040
)

var registerLabels = map[string]string{"3d": "status", "3e": "alarm", "3f": "type"}

// setRegisters stores the raw 3D/3E/3F registers and logs every change,
// so unknown bits (alarms in particular) can be mapped by provoking them.
func (c *Controller) setRegisters(r *Room, vals ...uint16) bool {
	if r.Registers == nil {
		r.Registers = map[string]string{}
	}
	room := r.Name
	if room == "" {
		room = "room " + r.ID
	}
	changed := false
	for i, name := range registerNames {
		v := fmt.Sprintf("%04x", vals[i])
		old, known := r.Registers[name]
		if known && old == v {
			continue
		}
		r.Registers[name] = v
		changed = true
		if known {
			c.log("%s register (%s) for %s changed %s -> %s", registerLabels[name], name, room, old, v)
		} else if name == "3e" && vals[i] != 0 {
			c.log("alarm register (3e) for %s is %s at start", room, v)
		}
	}
	ecoKnown := r.EcoActive != nil
	if setFlag(&r.EcoActive, vals[0]&ecoActiveMask != 0) {
		if ecoKnown {
			c.log("ECO for %s: %v", room, *r.EcoActive)
		}
		changed = true
	}
	if setFlag(&r.EcoAllowed, vals[2]&ecoAllowedMask != 0) {
		changed = true
	}
	for _, a := range []struct {
		dst  **bool
		mask uint16
		text string
	}{
		{&r.RadioAlarm, radioAlarmMask, "radio alarm for %s: the controller has lost contact with the thermostat"},
		{&r.BatteryAlarm, batteryAlarmMask, "battery alarm for %s: replace the thermostat's batteries"},
		{&r.TechnicalAlarm, technicalAlarmMask, "technical alarm for %s"},
	} {
		on := vals[1]&a.mask != 0
		if on && (*a.dst == nil || !**a.dst) {
			c.log(a.text, room)
		} else if !on && *a.dst != nil && **a.dst {
			c.log("%s cleared", strings.SplitN(fmt.Sprintf(a.text, room), ":", 2)[0])
		}
		if setFlag(a.dst, on) {
			changed = true
		}
	}
	return changed
}

// setRaw stores one raw register (hex) and logs changes. 3C is believed to
// be the ECO offset ("ECO justering" on the I-167); exposed raw until the
// encoding is confirmed.
func (c *Controller) setRaw(r *Room, name string, val uint16) bool {
	if r.Registers == nil {
		r.Registers = map[string]string{}
	}
	v := fmt.Sprintf("%04x", val)
	old, known := r.Registers[name]
	if known && old == v {
		return false
	}
	r.Registers[name] = v
	if known {
		room := r.Name
		if room == "" {
			room = "room " + r.ID
		}
		c.log("register %s for %s changed %s -> %s", name, room, old, v)
	}
	return true
}

// setSettings stores register 35, the room settings echoed in the
// settings block (first word), and logs changes.
func (c *Controller) setSettings(r *Room) bool {
	if len(r.block) < 2 {
		return false
	}
	if r.Registers == nil {
		r.Registers = map[string]string{}
	}
	v := fmt.Sprintf("%04x", u16(r.block, 0))
	old, known := r.Registers["35"]
	if known && old == v {
		return false
	}
	r.Registers["35"] = v
	if known {
		room := r.Name
		if room == "" {
			room = "room " + r.ID
		}
		c.log("settings register (35) for %s changed %s -> %s", room, old, v)
	}
	return true
}
