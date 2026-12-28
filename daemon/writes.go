package main

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

// Writing a setpoint (as observed from the original firmware):
//
//  1. The R-167 sets byte [11] of its next name-frame acknowledgement to
//     0x80|channel: "I have a change for this channel".
//       14 FF 3C 1A 1F 80 08 00 00 00 00 92 00 00 00
//  2. The I-167 asks for it with a short frame naming the room address:
//       14 FF 3C 1A 1F 85 01 00 4A 00 08
//  3. The R-167 answers with the room's 12 settings bytes (as seen in the
//     controller's room header) followed by the new setpoint, the room's
//     ECO offset (register 3C; zero in this capture) and four zero bytes:
//       14 FF 3C 1A 1F 85 01 00 4A 00 08 88 00 00 64 02 4E 03 02 02 A8 03 14 02 F9 00 00 00 00 00 00
//  4. The controller broadcasts the room header with the new setpoint,
//     which is how the write is confirmed.

const (
	// The I-167 sometimes needs well over 10 s to pass a change on, and
	// flagging the write again restarts its work, so resend sparingly.
	writeTimeout     = 2 * time.Minute
	writeResendAfter = 30 * time.Second
	// A confirmation this long after the timeout is still recognised as
	// our write rather than logged as a change made on the system.
	writeLateWindow = 2 * time.Minute
)

type lateWrite struct {
	value float64
	until time.Time
}

type pendingWrite struct {
	addr     byte
	ch       byte
	raw      uint16
	value    float64
	created  time.Time
	sentAt   time.Time
	attempts int
	done     func(error)
}

// cToRaw converts °C to the system's 0.1 °F encoding.
func cToRaw(c float64) uint16 {
	return uint16(int16(math.Round((c*1.8 + 32) * 10)))
}

// SetSetpoint queues a setpoint change for a room (id = address in hex).
// done is called exactly once, with nil when the controller confirms the
// new value, or with an error. It may be called with the controller lock
// held, so it must not block.
func (c *Controller) SetSetpoint(id string, value float64, done func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, err := strconv.ParseUint(id, 16, 8)
	if err != nil {
		done(fmt.Errorf("invalid room id %q", id))
		return
	}
	addr := byte(a)
	r := c.rooms[addr]
	if r == nil {
		done(fmt.Errorf("unknown room %q", id))
		return
	}
	if len(r.block) != 12 || r.ecoOffset == nil {
		done(errors.New("room settings not received yet, try again shortly"))
		return
	}
	if r.block[0]&0x08 == 0 {
		done(fmt.Errorf("remote control of %s is off on the I-167 (Thermostat override / Fjärrstyra termostat)", r.Name))
		return
	}
	value = math.Round(value*2) / 2
	if r.Min != nil && value < *r.Min || r.Max != nil && value > *r.Max {
		done(fmt.Errorf("%.1f °C is outside the room's limits", value))
		return
	}
	ch := byte(r.Channel)
	if old := c.writes[addr]; old != nil {
		old.done(errors.New("superseded by a newer setpoint"))
	}
	c.writes[addr] = &pendingWrite{addr: addr, ch: ch, raw: cToRaw(value), value: value, created: time.Now(), done: done}
	c.log("setpoint %.1f queued for %s (0x%02X)", value, r.Name, addr)
}

// expireWrites fails setpoint writes that have waited too long. Also called
// periodically, so they time out even when the I-167 has gone silent.
func (c *Controller) expireWrites(now time.Time) {
	for addr, w := range c.writes {
		if now.Sub(w.created) <= writeTimeout {
			continue
		}
		c.log("setpoint write for 0x%02X timed out", addr)
		w.done(errors.New("the heating system did not confirm the new setpoint"))
		delete(c.writes, addr)
		c.lateWrites[addr] = lateWrite{value: w.value, until: now.Add(writeLateWindow)}
	}
}

// writeFlag returns the value for byte [11] of the next acknowledgement:
// 0x80|channel when a write is waiting to be picked up, otherwise 0.
func (c *Controller) writeFlag(now time.Time) byte {
	c.expireWrites(now)
	c.roomSettingsTick(now)
	var next *pendingWrite
	for _, w := range c.writes {
		if !w.sentAt.IsZero() && now.Sub(w.sentAt) < writeResendAfter {
			continue // sent, waiting for confirmation
		}
		if next == nil || w.created.Before(next.created) {
			next = w
		}
	}
	if next == nil {
		var first *pendingRoomSetting
		for _, w := range c.roomWrites {
			if !w.sentAt.IsZero() && now.Sub(w.sentAt) < writeResendAfter {
				continue
			}
			if first == nil || w.created.Before(first.created) {
				first = w
			}
		}
		if first != nil {
			return 0x80 | first.ch
		}
		return c.ecoFlag(now) | c.settingsFlag(now) | c.clockFlag(now)
	}
	return 0x80 | next.ch
}

// onWriteQuery answers the I-167's request for a pending change.
func (c *Controller) onWriteQuery(p []byte, now time.Time) {
	addr := p[8]
	w := c.writes[addr]
	r := c.rooms[addr]
	if r == nil || len(r.block) != 12 || r.ecoOffset == nil {
		c.log("write query for 0x%02X without a pending change, ignored: % X", addr, p)
		return
	}
	block := append([]byte{}, r.block...)
	settings := c.putRoomSettings(addr, block)
	if w == nil && (settings == 0 || r.setpointRaw == nil) {
		c.log("write query for 0x%02X without a pending change, ignored: % X", addr, p)
		return
	}
	frame := []byte{0x14, 0xFF, 0x3C, 0x1A, 0x1F, 0x85, 0x01, 0x00, addr, 0x00, 0x08}
	frame = append(frame, block...)
	// setpoint (3B), then the ECO offset (3C) as the room has it – sending
	// zero here resets the offset – then four bytes left at zero as the
	// original firmware did
	off := *r.ecoOffset
	var raw uint16
	if w != nil {
		raw = w.raw
	} else {
		raw = *r.setpointRaw // unchanged
	}
	frame = append(frame, byte(raw>>8), byte(raw), byte(off>>8), byte(off), 0, 0, 0, 0)
	if err := c.radio.Send(frame); err != nil {
		c.log("TX room settings failed: %v", err)
		return
	}
	c.roomSettingsSent(addr, now)
	if w == nil {
		return
	}
	w.sentAt = now
	w.attempts++
	c.log("sent setpoint %.1f to %s (0x%02X), attempt %d", w.value, r.Name, addr, w.attempts)
}

// confirmWrite completes a pending write when the system reports the
// requested setpoint for that room.
func (c *Controller) confirmWrite(addr byte, raw uint16) {
	w := c.writes[addr]
	if w == nil || w.sentAt.IsZero() || raw != w.raw {
		return
	}
	delete(c.lateWrites, addr)
	c.log("setpoint %.1f confirmed for 0x%02X", w.value, addr)
	if r := c.rooms[addr]; r != nil {
		r.ownSetpoint = ptr(w.value)
	}
	delete(c.writes, addr)
	w.done(nil)
}

// lateConfirm reports whether a setpoint change is a write of ours that
// was confirmed after it had timed out.
func (c *Controller) lateConfirm(addr byte, value float64, now time.Time) bool {
	lw, ok := c.lateWrites[addr]
	if !ok {
		return false
	}
	delete(c.lateWrites, addr)
	if now.After(lw.until) || lw.value != value {
		return false
	}
	c.log("setpoint %.1f confirmed for 0x%02X after the write had timed out", value, addr)
	return true
}
