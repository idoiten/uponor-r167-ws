package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Settings of a room that its 12 settings bytes (registers 35-3A) hold.
// They are written with the same frame as a setpoint (see writes.go), which
// always carries all of them. Found in the I-167's firmware:
//
//	35 bit 0        bypass
//	36 high byte    comfort setting, % (4 and below: inactive)
//
// The I-167's menu allows bypass in at most two rooms per controller, but it
// does not check that for changes from the R-167, so it is done here.

type roomSetting int

const (
	roomBypass roomSetting = iota
	roomComfort
)

const (
	maxBypassRooms = 2
	minComfort     = 5
	maxComfort     = 12
)

func (s roomSetting) String() string {
	if s == roomBypass {
		return "bypass"
	}
	return "comfort setting"
}

// get reads the setting from a room's settings bytes.
func (s roomSetting) get(block []byte) int {
	if s == roomBypass {
		return int(block[1] & 0x01)
	}
	return comfortPercent(block)
}

func (s roomSetting) put(block []byte, v int) {
	if s == roomBypass {
		block[1] = block[1]&^0x01 | byte(v)
		return
	}
	block[2] = byte(v)
}

// comfortPercent is the comfort setting, 0 when inactive.
func comfortPercent(block []byte) int {
	if v := int(block[2]); v >= minComfort {
		return v
	}
	return 0
}

type roomSettingKey struct {
	addr    byte
	setting roomSetting
}

type pendingRoomSetting struct {
	ch       byte
	want     int
	created  time.Time
	sentAt   time.Time
	attempts int
	dones    []func(error)
}

func (c *Controller) finishRoomSetting(k roomSettingKey, err error) {
	w := c.roomWrites[k]
	delete(c.roomWrites, k)
	for _, d := range w.dones {
		d(err)
	}
}

// SetRoomSetting queues a change of one setting in a room (id = address in
// hex). done works as for SetSetpoint.
func (c *Controller) SetRoomSetting(id string, s roomSetting, want int, done func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, err := strconv.ParseUint(id, 16, 8)
	if err != nil {
		done(fmt.Errorf("invalid room id %q", id))
		return
	}
	r := c.rooms[byte(a)]
	if r == nil {
		done(fmt.Errorf("unknown room %q", id))
		return
	}
	if len(r.block) != 12 || r.ecoOffset == nil || r.setpointRaw == nil {
		done(errors.New("room settings not received yet, try again shortly"))
		return
	}
	if s == roomBypass && want != 0 && want != 1 ||
		s == roomComfort && want != 0 && (want < minComfort || want > maxComfort) {
		done(fmt.Errorf("invalid value %d for %s", want, s))
		return
	}
	k := roomSettingKey{r.addr, s}
	old := c.roomWrites[k]
	if old != nil && old.want == want {
		old.dones = append(old.dones, done) // wait for the one already queued
		return
	}
	if s == roomBypass && want == 1 && s.get(r.block) == 0 {
		if err := c.bypassAllowed(r); err != nil {
			done(err)
			return
		}
	}
	inFlight := false
	if old != nil {
		inFlight = !old.sentAt.IsZero()
		c.finishRoomSetting(k, errors.New("superseded by a newer change"))
	}
	// A replaced change that was already sent may still take effect, so
	// then the new one is sent whatever was last reported.
	if !inFlight && s.get(r.block) == want {
		done(nil)
		return
	}
	c.roomWrites[k] = &pendingRoomSetting{ch: byte(r.Channel), want: want, created: time.Now(), dones: []func(error){done}}
	c.log("%s %d queued for %s (0x%02X)", s, want, r.Name, r.addr)
}

// bypassAllowed checks the limit of rooms with bypass on r's controller
// (the high half of the channel number). A room where bypass is being
// turned off counts until that is confirmed.
func (c *Controller) bypassAllowed(r *Room) error {
	var on []string
	for ch, name := range c.names {
		if ch>>4 != byte(r.Channel)>>4 || ch == byte(r.Channel) {
			continue
		}
		o := c.rooms[c.chanAddr[ch]]
		if _, ok := c.chanAddr[ch]; !ok || o == nil || len(o.block) != 12 {
			if c.recordTries[ch] >= maxFirstTries {
				continue // a name without a thermostat
			}
			return errors.New("not all rooms have been heard yet, try again shortly")
		}
		w := c.roomWrites[roomSettingKey{o.addr, roomBypass}]
		if roomBypass.get(o.block) == 1 || w != nil && w.want == 1 {
			on = append(on, name)
		}
	}
	if len(on) < maxBypassRooms {
		return nil
	}
	sort.Strings(on)
	return fmt.Errorf("at most %d rooms can have bypass, and it is already on in %s", maxBypassRooms, strings.Join(on, " and "))
}

// roomSettingsTick fails changes that have waited too long.
func (c *Controller) roomSettingsTick(now time.Time) {
	for k, w := range c.roomWrites {
		if now.Sub(w.created) > writeTimeout {
			c.log("%s change for 0x%02X timed out (%d attempts)", k.setting, k.addr, w.attempts)
			c.finishRoomSetting(k, errors.New("the heating system did not confirm the change"))
		}
	}
}

// putRoomSettings applies a room's waiting changes to a copy of its block.
// Also used when only a setpoint is sent: a change that is not confirmed
// yet must not be undone by it.
func (c *Controller) putRoomSettings(addr byte, block []byte) (n int) {
	for k, w := range c.roomWrites {
		if k.addr == addr {
			k.setting.put(block, w.want)
			n++
		}
	}
	return n
}

func (c *Controller) roomSettingsSent(addr byte, now time.Time) {
	for k, w := range c.roomWrites {
		if k.addr == addr {
			w.sentAt = now
			w.attempts++
			c.log("sent %s %d to 0x%02X, attempt %d", k.setting, w.want, addr, w.attempts)
		}
	}
}

// confirmRoomSettings completes changes that the system reports as made.
func (c *Controller) confirmRoomSettings(r *Room) {
	for k, w := range c.roomWrites {
		if k.addr == r.addr && !w.sentAt.IsZero() && k.setting.get(r.block) == w.want {
			c.log("%s %d confirmed for %s after %.0f s", k.setting, w.want, r.Name, time.Since(w.created).Seconds())
			c.finishRoomSetting(k, nil)
		}
	}
}

// setBlock stores a room's settings bytes as just received.
func (c *Controller) setBlock(r *Room, b []byte) (changed bool) {
	r.block = append([]byte{}, b...)
	c.confirmRoomSettings(r)
	if p := comfortPercent(r.block); r.ComfortSetting == nil || *r.ComfortSetting != p {
		if r.ComfortSetting != nil {
			c.log("comfort setting for %s changed from %d to %d", r.Name, *r.ComfortSetting, p)
		}
		r.ComfortSetting = &p
		changed = true
	}
	known := r.RemoteControl != nil
	if setFlag(&r.RemoteControl, r.block[0]&0x08 != 0) {
		if known {
			c.log("remote control of %s: %v", r.Name, *r.RemoteControl)
		}
		changed = true
	}
	return changed
}

// setSetpointRaw remembers the setpoint as sent by the system, once it has
// been accepted, so it can be sent back unchanged.
func setSetpointRaw(r *Room, p []byte, i int) {
	if r != nil && r.Setpoint != nil && *r.Setpoint == tempC(p, i) {
		v := u16(p, i)
		r.setpointRaw = &v
	}
}
