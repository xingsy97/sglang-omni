//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

// Linux input key codes (from <linux/input-event-codes.h>).
const (
	linKeyEsc        uint16 = 1
	linKeyTab        uint16 = 15
	linKeyEnter      uint16 = 28
	linKeyLeftCtrl   uint16 = 29
	linKeyRightCtrl  uint16 = 97
	linKeyLeftShift  uint16 = 42
	linKeyRightShift uint16 = 54
	linKeyLeftAlt    uint16 = 56
	linKeyRightAlt   uint16 = 100
	linKeyLeftMeta   uint16 = 125
	linKeyRightMeta  uint16 = 126
	linKeySpace      uint16 = 57
	linKeyBackspace  uint16 = 14
	linKeyC          uint16 = 46
	linKeyV          uint16 = 47
	linKeyFn         uint16 = 0x1d0
)

// Linux uinput ioctl numbers (identical on amd64 and arm64).
const (
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiDevCreate  = 0x00005501
	uiDevDestroy = 0x00005502
	evSyn        = 0x00
	synReport    = 0x00
	busUSB       = 0x03
)

type uinputUserDev struct {
	Name      [80]byte
	ID        struct{ BusType, Vendor, Product, Version uint16 }
	FFEffects uint32
	AbsMax    [64]int32
	AbsMin    [64]int32
	AbsFuzz   [64]int32
	AbsFlat   [64]int32
}

// postKeyChord injects a key chord through /dev/uinput in pure Go (no CGO).
func postUinputChord(modifiers []uint16, key uint16) error {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	fd := f.Fd()
	if err := ioctlInt(fd, uiSetEvBit, evKey); err != nil {
		return err
	}
	if err := ioctlInt(fd, uiSetEvBit, evSyn); err != nil {
		return err
	}
	for _, m := range modifiers {
		_ = ioctlInt(fd, uiSetKeyBit, uintptr(m))
	}
	_ = ioctlInt(fd, uiSetKeyBit, uintptr(key))

	var dev uinputUserDev
	copy(dev.Name[:], "voxtnew-helper-virtual-keyboard")
	dev.ID.BusType = busUSB
	dev.ID.Vendor = 0x1234
	dev.ID.Product = 0x5678
	dev.ID.Version = 1
	if err := binary.Write(f, binary.LittleEndian, &dev); err != nil {
		return err
	}
	if err := ioctlInt(fd, uiDevCreate, 0); err != nil {
		return err
	}
	defer func() { _ = ioctlInt(fd, uiDevDestroy, 0) }()

	// Give the compositor/libinput a brief moment to attach the virtual device.
	time.Sleep(35 * time.Millisecond)

	for _, m := range modifiers {
		if err := writeInputEvent(f, evKey, m, 1); err != nil {
			return err
		}
	}
	if err := writeInputEvent(f, evKey, key, 1); err != nil {
		return err
	}
	_ = writeInputEvent(f, evSyn, synReport, 0)
	time.Sleep(15 * time.Millisecond)

	_ = writeInputEvent(f, evKey, key, 0)
	for i := len(modifiers) - 1; i >= 0; i-- {
		_ = writeInputEvent(f, evKey, modifiers[i], 0)
	}
	_ = writeInputEvent(f, evSyn, synReport, 0)
	time.Sleep(15 * time.Millisecond)
	return nil
}

func ioctlInt(fd, req, val uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, val)
	if errno != 0 {
		return errno
	}
	return nil
}

func writeInputEvent(f *os.File, evType, code uint16, value int32) error {
	var buf [inputEventBytes]byte
	binary.LittleEndian.PutUint16(buf[16:18], evType)
	binary.LittleEndian.PutUint16(buf[18:20], code)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(value))
	_, err := f.Write(buf[:])
	return err
}

// Keep unsafe referenced for alignment sanity checks in future uinput structs.
var _ = unsafe.Sizeof(uinputUserDev{})

// macKeyToLinuxCode maps common macOS kVK_* codes used by Voxt into Linux KEY_* codes.
func macKeyToLinuxCode(k int) (uint16, bool) {
	m := map[int]uint16{
		0: 30, 1: 31, 2: 32, 3: 33, 4: 35, 5: 34, 6: 44, 7: 45,
		8: linKeyC, 9: linKeyV, 11: 48, 12: 16, 13: 17, 14: 18, 15: 19,
		16: 21, 17: 20, 31: 24, 32: 22, 34: 23, 35: 25,
		36: linKeyEnter, 37: 38, 38: 36, 40: 37, 45: 49, 46: 50,
		48: linKeyTab, 49: linKeySpace, 51: linKeyBackspace, 53: linKeyEsc,
	}
	v, ok := m[k]
	return v, ok
}

func linuxCodeToKeyEvent(code uint16, pressed bool, at time.Time) (keyEvent, bool) {
	switch code {
	case linKeyLeftCtrl:
		return keyEvent{macKey: -1, mod: proto.ModControl, side: proto.SideLeft, pressed: pressed, at: at}, true
	case linKeyRightCtrl:
		return keyEvent{macKey: -1, mod: proto.ModControl, side: proto.SideRight, pressed: pressed, at: at}, true
	case linKeyLeftShift:
		return keyEvent{macKey: -1, mod: proto.ModShift, side: proto.SideLeft, pressed: pressed, at: at}, true
	case linKeyRightShift:
		return keyEvent{macKey: -1, mod: proto.ModShift, side: proto.SideRight, pressed: pressed, at: at}, true
	case linKeyLeftAlt:
		return keyEvent{macKey: -1, mod: proto.ModOption, side: proto.SideLeft, pressed: pressed, at: at}, true
	case linKeyRightAlt:
		return keyEvent{macKey: -1, mod: proto.ModOption, side: proto.SideRight, pressed: pressed, at: at}, true
	case linKeyLeftMeta:
		return keyEvent{macKey: -1, mod: proto.ModCommand, side: proto.SideLeft, pressed: pressed, at: at}, true
	case linKeyRightMeta:
		return keyEvent{macKey: -1, mod: proto.ModCommand, side: proto.SideRight, pressed: pressed, at: at}, true
	case linKeyFn:
		return keyEvent{macKey: -1, mod: proto.ModFn, side: proto.SideAny, pressed: pressed, at: at}, true
	}
	for mac, lin := range map[int]uint16{
		0: 30, 8: linKeyC, 9: linKeyV, 36: linKeyEnter, 48: linKeyTab, 49: linKeySpace, 53: linKeyEsc,
	} {
		if lin == code {
			return keyEvent{macKey: mac, pressed: pressed, at: at}, true
		}
	}
	return keyEvent{}, false
}

func linuxKeyDisplayName(code uint16) string {
	switch code {
	case linKeyRightAlt:
		return "RightOption"
	case linKeyLeftAlt:
		return "LeftOption"
	case linKeyRightCtrl:
		return "RightControl"
	case linKeyLeftCtrl:
		return "LeftControl"
	case linKeySpace:
		return "Space"
	case linKeyEnter:
		return "Return"
	case linKeyEsc:
		return "Escape"
	default:
		return fmt.Sprintf("Key%d", code)
	}
}

func protoModifiersToLinux(mods []string) []uint16 {
	out := make([]uint16, 0, len(mods))
	for _, m := range mods {
		switch m {
		case proto.ModControl:
			out = append(out, linKeyLeftCtrl)
		case proto.ModShift:
			out = append(out, linKeyLeftShift)
		case proto.ModOption:
			out = append(out, linKeyLeftAlt)
		case proto.ModCommand:
			out = append(out, linKeyLeftMeta)
		}
	}
	return out
}
