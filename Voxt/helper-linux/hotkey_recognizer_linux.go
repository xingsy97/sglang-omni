//go:build linux

package main

import (
	"sync"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type keyEvent struct {
	macKey  int    // macOS virtual key code (kVK_*), -1 if modifier-only
	mod     string // proto.Mod*, "" if non-modifier
	side    string // proto.SideLeft | proto.SideRight
	pressed bool
	at      time.Time
}

type hotkeyRecognizer struct {
	mu           sync.Mutex
	bindings     []proto.HotkeyBinding
	cancel       *proto.HotkeyBinding
	active       bool
	generation   int64
	longPressDur time.Duration
	doubleTapDur time.Duration
	tapMaxDur    time.Duration

	// Current held modifier sides: mod -> side set.
	modsDown map[string]map[string]bool
	// Active long-press binding currently down.
	longDownID    string
	longDownStart time.Time
	// Pending tap for double-tap detection.
	lastTapID   string
	lastTapTime time.Time
	// Pressed non-modifier key down state.
	keyDownAt map[int]time.Time
	events    int
}

func newHotkeyRecognizer() *hotkeyRecognizer {
	return &hotkeyRecognizer{
		longPressDur: 300 * time.Millisecond,
		doubleTapDur: 500 * time.Millisecond,
		tapMaxDur:    1500 * time.Millisecond,
		modsDown:     map[string]map[string]bool{},
		keyDownAt:    map[int]time.Time{},
	}
}

func (r *hotkeyRecognizer) configure(p proto.HotkeyConfigureParams) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.Generation > 0 && p.Generation < r.generation {
		return
	}
	if p.Generation > 0 {
		r.generation = p.Generation
	}
	r.bindings = append([]proto.HotkeyBinding(nil), p.Bindings...)
	if p.Cancel != nil {
		c := *p.Cancel
		r.cancel = &c
	} else {
		r.cancel = nil
	}
	r.active = p.Active
	if p.LongPressMS > 0 {
		r.longPressDur = time.Duration(p.LongPressMS * float64(time.Millisecond))
	}
	if p.DoubleTapMS > 0 {
		r.doubleTapDur = time.Duration(p.DoubleTapMS * float64(time.Millisecond))
	}
	if p.TapMaxMS > 0 {
		r.tapMaxDur = time.Duration(p.TapMaxMS * float64(time.Millisecond))
	}
}

func (r *hotkeyRecognizer) stats() (bindings, events int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bindings), r.events
}

func (r *hotkeyRecognizer) process(ev keyEvent, monoMS float64) []proto.HotkeyEventParams {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events++

	if ev.mod != "" {
		if r.modsDown[ev.mod] == nil {
			r.modsDown[ev.mod] = map[string]bool{}
		}
		if ev.pressed {
			r.modsDown[ev.mod][ev.side] = true
		} else {
			delete(r.modsDown[ev.mod], ev.side)
			if len(r.modsDown[ev.mod]) == 0 {
				delete(r.modsDown, ev.mod)
			}
		}
	}

	var out []proto.HotkeyEventParams
	if ev.pressed {
		if ev.macKey >= 0 {
			r.keyDownAt[ev.macKey] = ev.at
			if r.active && r.cancel != nil && r.matchesBinding(*r.cancel, ev.macKey) {
				return append(out, proto.HotkeyEventParams{
					Binding:    proto.HotkeyCancel,
					Phase:      proto.PhaseTrigger,
					Behavior:   proto.BehaviorTap,
					T:          monoMS,
					Generation: r.generation,
				})
			}
		}
		for _, b := range r.bindings {
			if !r.matchesBinding(b, ev.macKey) {
				continue
			}
			switch b.Behavior {
			case proto.BehaviorTap:
				if b.Key != nil {
					out = append(out, proto.HotkeyEventParams{
						Binding: b.ID, Phase: proto.PhaseTrigger, Behavior: proto.BehaviorTap,
						T: monoMS, Generation: r.generation,
					})
				}
			case proto.BehaviorLongPress:
				if r.longDownID == "" {
					r.longDownID = b.ID
					r.longDownStart = ev.at
					out = append(out, proto.HotkeyEventParams{
						Binding: b.ID, Phase: proto.PhaseDown, Behavior: proto.BehaviorLongPress,
						T: monoMS, Generation: r.generation,
					})
				}
			}
		}
		return out
	}

	// Key or modifier released.
	if r.longDownID != "" {
		held := float64(ev.at.Sub(r.longDownStart).Microseconds()) / 1000.0
		id := r.longDownID
		r.longDownID = ""
		out = append(out, proto.HotkeyEventParams{
			Binding: id, Phase: proto.PhaseUp, Behavior: proto.BehaviorLongPress,
			HeldMS: held, T: monoMS, Generation: r.generation,
		})
	}
	if ev.macKey >= 0 {
		delete(r.keyDownAt, ev.macKey)
	}
	if ev.mod != "" && len(r.modsDown) == 0 {
		for _, b := range r.bindings {
			if b.Key != nil || b.Button != nil {
				continue
			}
			if b.Behavior == proto.BehaviorDoubleTap && hasModFamily(b.Modifiers, ev.mod) {
				if r.lastTapID == b.ID && ev.at.Sub(r.lastTapTime) <= r.doubleTapDur {
					r.lastTapID = ""
					out = append(out, proto.HotkeyEventParams{
						Binding: b.ID, Phase: proto.PhaseTrigger, Behavior: proto.BehaviorDoubleTap,
						T: monoMS, Generation: r.generation,
					})
				} else {
					r.lastTapID = b.ID
					r.lastTapTime = ev.at
				}
			}
		}
	}
	return out
}

func (r *hotkeyRecognizer) matchesBinding(b proto.HotkeyBinding, macKey int) bool {
	if b.Key != nil && *b.Key != macKey {
		return false
	}
	if b.Key == nil && macKey >= 0 {
		return false
	}
	if len(b.Modifiers) != len(r.modsDown) {
		return false
	}
	for mod, wantSide := range b.Modifiers {
		sides, ok := r.modsDown[mod]
		if !ok || len(sides) == 0 {
			return false
		}
		if wantSide != "" && wantSide != proto.SideAny && !sides[wantSide] {
			return false
		}
	}
	return true
}

func hasModFamily(mods map[string]string, target string) bool {
	_, ok := mods[target]
	return ok
}
