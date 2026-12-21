//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type outputClaim struct {
	Device  proto.OutputDevice `json:"device"`
	PID     int                `json:"pid"`
	Journal string             `json:"journal,omitempty"`
}

type linuxOutput struct {
	server  *helperServer
	mu      sync.Mutex
	claims  map[string]outputClaim
	watchCh chan struct{}
}

func newLinuxOutput(s *helperServer) *linuxOutput {
	return &linuxOutput{
		server: s,
		claims: map[string]outputClaim{},
	}
}

func (o *linuxOutput) close() {
	o.stopWatch()
	o.releaseAll()
}

func (o *linuxOutput) stopWatch() {
	o.mu.Lock()
	ch := o.watchCh
	o.watchCh = nil
	o.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (o *linuxOutput) currentState() proto.OutputState {
	sink, err := defaultSinkName()
	if err != nil || sink == "" {
		return proto.OutputState{}
	}
	muted, ok := sinkMuted(sink)
	st := proto.OutputState{
		Device:   &proto.OutputDevice{UID: sink, Name: sink},
		Settable: ok,
	}
	if ok {
		st.Muted = &muted
	}
	return st
}

func (o *linuxOutput) releaseAll() {
	o.mu.Lock()
	claims := make([]outputClaim, 0, len(o.claims))
	for _, c := range o.claims {
		claims = append(claims, c)
	}
	o.claims = map[string]outputClaim{}
	o.mu.Unlock()

	for _, c := range claims {
		_ = setSinkMute(c.Device.UID, false)
		removeClaimFile(c.Journal, c.Device.UID)
	}
}

func (s *helperServer) handleOutputWatch(msg proto.Message) {
	p, err := decodeParams[proto.OutputWatchParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid output.watch: %v", err)
		return
	}
	s.outputAudio.stopWatch()
	st := s.outputAudio.currentState()
	if p.On {
		stop := make(chan struct{})
		s.outputAudio.mu.Lock()
		s.outputAudio.watchCh = stop
		s.outputAudio.mu.Unlock()
		go func(last proto.OutputState) {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					cur := s.outputAudio.currentState()
					if !outputStateEqual(cur, last) {
						last = cur
						s.notify(proto.MethodOutputChanged, cur)
					}
				}
			}
		}(st)
	}
	s.result(msg.ID, st)
}

func (s *helperServer) handleOutputMute(msg proto.Message) {
	p, err := decodeParams[proto.OutputMuteParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid output.mute: %v", err)
		return
	}
	uid := p.Device.UID
	if uid == "" {
		uid, _ = defaultSinkName()
	}
	muted, ok := sinkMuted(uid)
	if !ok {
		s.fail(msg.ID, proto.CodeDeviceUnavailable, "output sink %q unavailable", uid)
		return
	}
	if muted {
		s.result(msg.ID, proto.OutputMuteResult{
			Took:  false,
			State: proto.OutputState{Device: &proto.OutputDevice{UID: uid, Name: p.Device.Name}, Muted: &muted, Settable: true},
		})
		return
	}
	claim := outputClaim{Device: proto.OutputDevice{UID: uid, Name: p.Device.Name}, PID: os.Getpid(), Journal: p.Journal}
	if p.Journal != "" {
		if err := writeClaimFile(p.Journal, claim); err != nil {
			s.fail(msg.ID, proto.CodeInternal, "write mute journal: %v", err)
			return
		}
	}
	if err := setSinkMute(uid, true); err != nil {
		removeClaimFile(p.Journal, uid)
		s.fail(msg.ID, proto.CodeDeviceUnavailable, "mute sink %q: %v", uid, err)
		return
	}
	s.outputAudio.mu.Lock()
	s.outputAudio.claims[uid] = claim
	s.outputAudio.mu.Unlock()
	nowMuted := true
	s.result(msg.ID, proto.OutputMuteResult{
		Took:  true,
		State: proto.OutputState{Device: &claim.Device, Muted: &nowMuted, Settable: true},
	})
}

func (s *helperServer) handleOutputRelease(msg proto.Message) {
	p, err := decodeParams[proto.OutputReleaseParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid output.release: %v", err)
		return
	}
	s.outputAudio.mu.Lock()
	claim, ok := s.outputAudio.claims[p.Device.UID]
	if ok {
		delete(s.outputAudio.claims, p.Device.UID)
	}
	s.outputAudio.mu.Unlock()
	if !ok {
		s.result(msg.ID, proto.OutputReleaseResult{Unmuted: false})
		return
	}
	unmuted := false
	if p.Unmute {
		if m, exists := sinkMuted(claim.Device.UID); exists && m {
			if setSinkMute(claim.Device.UID, false) == nil {
				unmuted = true
			}
		}
	}
	removeClaimFile(claim.Journal, claim.Device.UID)
	s.result(msg.ID, proto.OutputReleaseResult{Unmuted: unmuted})
}

func (s *helperServer) handleOutputRecover(msg proto.Message) {
	p, err := decodeParams[proto.OutputRecoverParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid output.recover: %v", err)
		return
	}
	entries, err := os.ReadDir(p.Journal)
	if err != nil {
		s.result(msg.ID, proto.OutputRecoverResult{})
		return
	}
	var restored []proto.OutputDevice
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		fp := filepath.Join(p.Journal, e.Name())
		raw, err := os.ReadFile(fp)
		if err != nil {
			continue
		}
		var c outputClaim
		if json.Unmarshal(raw, &c) == nil && c.Device.UID != "" {
			if m, ok := sinkMuted(c.Device.UID); ok && m {
				if setSinkMute(c.Device.UID, false) == nil {
					restored = append(restored, c.Device)
				}
			}
		}
		_ = os.Remove(fp)
	}
	s.result(msg.ID, proto.OutputRecoverResult{Restored: restored})
}

func (s *helperServer) handleOutputPlaying(msg proto.Message) {
	out, err := exec.Command("pactl", "list", "short", "sink-inputs").Output()
	if err != nil {
		s.result(msg.ID, proto.OutputPlayingResult{Others: false})
		return
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	others := false
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			others = true
			break
		}
	}
	s.result(msg.ID, proto.OutputPlayingResult{Others: others})
}

func defaultSinkName() (string, error) {
	out, err := exec.Command("pactl", "get-default-sink").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func sinkMuted(sink string) (bool, bool) {
	out, err := exec.Command("pactl", "get-sink-mute", sink).Output()
	if err != nil {
		return false, false
	}
	return strings.Contains(strings.ToLower(string(out)), "yes"), true
}

func setSinkMute(sink string, mute bool) error {
	val := "0"
	if mute {
		val = "1"
	}
	return exec.Command("pactl", "set-sink-mute", sink, val).Run()
}

func claimFilePath(dir, uid string) string {
	safe := strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(uid)
	return filepath.Join(dir, "claim-"+safe+".json")
}

func writeClaimFile(dir string, c outputClaim) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(claimFilePath(dir, c.Device.UID), b, 0o600)
}

func removeClaimFile(dir, uid string) {
	if dir == "" || uid == "" {
		return
	}
	_ = os.Remove(claimFilePath(dir, uid))
}

func outputStateEqual(a, b proto.OutputState) bool {
	if a.Settable != b.Settable || a.IsMuted() != b.IsMuted() {
		return false
	}
	if (a.Device == nil) != (b.Device == nil) {
		return false
	}
	return a.Device == nil || a.Device.UID == b.Device.UID
}

// ---- mic.watch ----

type linuxMicWatcher struct {
	server  *helperServer
	mu      sync.Mutex
	watchCh chan struct{}
}

func newLinuxMicWatcher(s *helperServer) *linuxMicWatcher {
	return &linuxMicWatcher{server: s}
}

func (m *linuxMicWatcher) close() {
	m.mu.Lock()
	ch := m.watchCh
	m.watchCh = nil
	m.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (s *helperServer) handleMicWatch(msg proto.Message) {
	p, err := decodeParams[proto.MicWatchParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid mic.watch: %v", err)
		return
	}
	s.micWatch.close()
	cur := activeMicUsers()
	if p.On {
		stop := make(chan struct{})
		s.micWatch.mu.Lock()
		s.micWatch.watchCh = stop
		s.micWatch.mu.Unlock()
		go func(last string) {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					u := activeMicUsers()
					sig := micUsersSignature(u)
					if sig != last {
						last = sig
						s.notify(proto.MethodMicChanged, u)
					}
				}
			}
		}(micUsersSignature(cur))
	}
	s.result(msg.ID, cur)
}

func activeMicUsers() proto.MicUsers {
	out, err := exec.Command("pactl", "--format=json", "list", "source-outputs").Output()
	if err != nil {
		return proto.MicUsers{Apps: []proto.App{}}
	}
	var items []struct {
		Properties map[string]string `json:"properties"`
	}
	if json.Unmarshal(out, &items) != nil {
		return proto.MicUsers{Apps: []proto.App{}}
	}
	self := os.Getpid()
	seen := map[int]bool{}
	apps := []proto.App{}
	for _, it := range items {
		pid, _ := strconv.Atoi(it.Properties["application.process.id"])
		if pid <= 0 || pid == self || seen[pid] {
			continue
		}
		seen[pid] = true
		apps = append(apps, proto.App{
			PID:      pid,
			BundleID: it.Properties["application.process.binary"],
			Name:     it.Properties["application.name"],
		})
	}
	return proto.MicUsers{Apps: apps}
}

func micUsersSignature(u proto.MicUsers) string {
	var b strings.Builder
	for _, a := range u.Apps {
		fmt.Fprintf(&b, "%d:%s;", a.PID, a.BundleID)
	}
	return b.String()
}
