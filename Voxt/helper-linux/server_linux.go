//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type helperJob struct {
	method     string
	cancel     chan struct{}
	stop       chan struct{}
	done       chan struct{}
	cancelOnce sync.Once
	stopOnce   sync.Once
}

func newHelperJob(method string) *helperJob {
	return &helperJob{
		method: method,
		cancel: make(chan struct{}),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

func (j *helperJob) requestCancel() { j.cancelOnce.Do(func() { close(j.cancel) }) }
func (j *helperJob) requestStop()   { j.stopOnce.Do(func() { close(j.stop) }) }

func (j *helperJob) cancelled() bool {
	select {
	case <-j.cancel:
		return true
	default:
		return false
	}
}

func (j *helperJob) stopped() bool {
	select {
	case <-j.stop:
		return true
	default:
		return false
	}
}

type helperServer struct {
	output      *bufio.Writer
	writeMu     sync.Mutex
	initialized atomic.Bool
	started     time.Time
	shutdown    chan struct{}
	stopOnce    sync.Once

	jobsMu sync.Mutex
	jobs   map[string]*helperJob

	hotkeys     *linuxHotkeys
	outputAudio *linuxOutput
	micWatch    *linuxMicWatcher
	clipboard   *linuxClipboard
}

func newHelperServer(w io.Writer) *helperServer {
	s := &helperServer{
		output:   bufio.NewWriterSize(w, 64<<10),
		started:  time.Now(),
		shutdown: make(chan struct{}),
		jobs:     map[string]*helperJob{},
	}
	s.clipboard = newLinuxClipboard()
	s.outputAudio = newLinuxOutput(s)
	s.micWatch = newLinuxMicWatcher(s)
	s.hotkeys = newLinuxHotkeys(s)
	return s
}

func (s *helperServer) close() {
	s.cancelAllJobs()
	s.hotkeys.close()
	s.micWatch.close()
	s.outputAudio.close()
}

func (s *helperServer) releaseOutputClaims() {
	s.outputAudio.releaseAll()
}

func (s *helperServer) monotonicMS() float64 {
	return float64(time.Since(s.started).Microseconds()) / 1000.0
}

func implementedMethods() []string {
	return []string{
		proto.MethodHello,
		proto.MethodShutdown,
		proto.MethodJobCancel,
		proto.MethodPermissionsStatus,
		proto.MethodPermissionsRequest,
		proto.MethodCaptureDevices,
		proto.MethodCaptureStart,
		proto.MethodCaptureStop,
		proto.MethodCaptureSystem,
		proto.MethodHotkeyConfigure,
		proto.MethodHotkeyStatus,
		proto.MethodHotkeyRecord,
		proto.MethodHotkeyCancelRecord,
		proto.MethodAppFrontmost,
		proto.MethodAppList,
		proto.MethodAppConfigure,
		proto.MethodAppIcons,
		proto.MethodTextFocus,
		proto.MethodTextSelection,
		proto.MethodTextPaste,
		proto.MethodTextWaitForRestore,
		proto.MethodTextRead,
		proto.MethodBrowserURL,
		proto.MethodScreenWindow,
		proto.MethodClipboardImage,
		proto.MethodOutputWatch,
		proto.MethodOutputMute,
		proto.MethodOutputRelease,
		proto.MethodOutputRecover,
		proto.MethodOutputPlaying,
		proto.MethodMicWatch,
	}
}

func (s *helperServer) run(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), proto.MaxLine)
	for sc.Scan() {
		select {
		case <-s.shutdown:
			return nil
		default:
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		msg, err := proto.Decode(line)
		if err != nil {
			s.fail("", proto.CodeBadRequest, "decode: %v", err)
			continue
		}
		if msg.Kind() != proto.KindRequest {
			continue
		}
		s.serve(msg)
		select {
		case <-s.shutdown:
			return nil
		default:
		}
	}
	return sc.Err()
}

func (s *helperServer) send(msg proto.Message) {
	b, err := proto.Encode(msg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.output.Write(b)
	if len(b) == 0 || b[len(b)-1] != '\n' {
		_ = s.output.WriteByte('\n')
	}
	_ = s.output.Flush()
}

func (s *helperServer) result(id string, res any) {
	msg, err := proto.NewResult(id, res)
	if err != nil {
		s.fail(id, proto.CodeInternal, "encode result: %v", err)
		return
	}
	s.send(msg)
}

func (s *helperServer) fail(id, code, format string, args ...any) {
	s.send(proto.NewError(id, proto.Errorf(code, format, args...)))
}

func (s *helperServer) notify(method string, params any) {
	msg, err := proto.NewNotification(method, params)
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode notify:", err)
		return
	}
	s.send(msg)
}

func decodeParams[T any](msg proto.Message) (T, error) {
	var out T
	if len(msg.Params) == 0 {
		return out, nil
	}
	err := json.Unmarshal(msg.Params, &out)
	return out, err
}

func (s *helperServer) serve(msg proto.Message) {
	if msg.Method == proto.MethodHello {
		s.handleHello(msg)
		return
	}
	if !s.initialized.Load() {
		s.fail(msg.ID, proto.CodeNotInitialized, "helper.hello must come first")
		return
	}
	switch msg.Method {
	case proto.MethodShutdown:
		s.cancelAllJobs()
		s.outputAudio.releaseAll()
		s.result(msg.ID, proto.Empty{})
		s.stopOnce.Do(func() { close(s.shutdown) })
	case proto.MethodJobCancel:
		s.handleJobCancel(msg)
	case proto.MethodPermissionsStatus:
		s.handlePermissionsStatus(msg)
	case proto.MethodPermissionsRequest:
		s.handlePermissionsRequest(msg)
	case proto.MethodCaptureDevices:
		s.handleCaptureDevices(msg)
	case proto.MethodCaptureStart:
		s.handleCaptureStart(msg)
	case proto.MethodCaptureSystem:
		s.handleCaptureSystem(msg)
	case proto.MethodCaptureStop:
		s.handleCaptureStop(msg)
	case proto.MethodHotkeyConfigure:
		s.handleHotkeyConfigure(msg)
	case proto.MethodHotkeyStatus:
		s.handleHotkeyStatus(msg)
	case proto.MethodHotkeyRecord:
		s.handleHotkeyRecord(msg)
	case proto.MethodHotkeyCancelRecord:
		s.handleHotkeyCancelRecord(msg)
	case proto.MethodAppFrontmost:
		s.handleAppFrontmost(msg)
	case proto.MethodAppList:
		s.handleAppList(msg)
	case proto.MethodAppConfigure:
		s.result(msg.ID, proto.Empty{})
	case proto.MethodAppIcons:
		s.handleAppIcons(msg)
	case proto.MethodTextFocus:
		s.handleTextFocus(msg)
	case proto.MethodTextSelection:
		s.handleTextSelection(msg)
	case proto.MethodTextPaste:
		s.handleTextPaste(msg)
	case proto.MethodTextWaitForRestore:
		s.handleTextWaitForRestore(msg)
	case proto.MethodTextRead:
		s.handleTextRead(msg)
	case proto.MethodBrowserURL:
		s.handleBrowserURL(msg)
	case proto.MethodScreenWindow:
		s.handleScreenWindow(msg)
	case proto.MethodClipboardImage:
		s.handleClipboardImage(msg)
	case proto.MethodOutputWatch:
		s.handleOutputWatch(msg)
	case proto.MethodOutputMute:
		s.handleOutputMute(msg)
	case proto.MethodOutputRelease:
		s.handleOutputRelease(msg)
	case proto.MethodOutputRecover:
		s.handleOutputRecover(msg)
	case proto.MethodOutputPlaying:
		s.handleOutputPlaying(msg)
	case proto.MethodMicWatch:
		s.handleMicWatch(msg)
	default:
		s.fail(msg.ID, proto.CodeMethodNotFound, "method %q is not implemented on linux", msg.Method)
	}
}

func (s *helperServer) handleHello(msg proto.Message) {
	p, err := decodeParams[proto.HelloParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid hello params: %v", err)
		return
	}
	if p.Protocol != proto.Version {
		s.fail(msg.ID, proto.CodeProtocolMismatch, "unsupported protocol %d (want %d)", p.Protocol, proto.Version)
		return
	}
	s.initialized.Store(true)
	s.result(msg.ID, proto.HelloResult{
		Protocol: proto.Version,
		Version:  "linux-ubuntu-wayland-1",
		PID:      os.Getpid(),
		Methods:  implementedMethods(),
	})
}

func (s *helperServer) registerJob(id, method string) *helperJob {
	job := newHelperJob(method)
	s.jobsMu.Lock()
	s.jobs[id] = job
	s.jobsMu.Unlock()
	return job
}

func (s *helperServer) unregisterJob(id string, job *helperJob) {
	close(job.done)
	s.jobsMu.Lock()
	if s.jobs[id] == job {
		delete(s.jobs, id)
	}
	s.jobsMu.Unlock()
}

func (s *helperServer) getJob(id string) *helperJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	return s.jobs[id]
}

func (s *helperServer) handleJobCancel(msg proto.Message) {
	p, err := decodeParams[proto.CancelParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid job.cancel params: %v", err)
		return
	}
	job := s.getJob(p.Job)
	if job == nil {
		s.result(msg.ID, proto.CancelResult{Cancelled: false})
		return
	}
	job.requestCancel()
	s.result(msg.ID, proto.CancelResult{Cancelled: true})
}

func (s *helperServer) cancelAllJobs() {
	s.jobsMu.Lock()
	list := make([]*helperJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		list = append(list, j)
	}
	s.jobsMu.Unlock()
	for _, j := range list {
		j.requestCancel()
	}
	for _, j := range list {
		<-j.done
	}
}
