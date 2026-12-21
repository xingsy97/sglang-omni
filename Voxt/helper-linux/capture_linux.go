//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

func (s *helperServer) handleCaptureDevices(msg proto.Message) {
	sources, defSrc, err := listPipeWireSources()
	if err != nil {
		s.result(msg.ID, proto.DevicesResult{Devices: []proto.CaptureDevice{}})
		return
	}
	s.result(msg.ID, proto.DevicesResult{Devices: captureDevicesFromSources(sources, defSrc)})
}

func (s *helperServer) handleCaptureStart(msg proto.Message) {
	p, err := decodeParams[proto.CaptureParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid capture.start: %v", err)
		return
	}
	job := s.registerJob(msg.ID, proto.MethodCaptureStart)
	go s.runCaptureJob(msg.ID, job, captureSpec{
		devices:    p.Devices,
		sampleRate: p.SampleRate,
		frameMS:    p.FrameMS,
		levelHz:    p.LevelHz,
		maxSeconds: p.MaxSeconds,
		systemLoop: false,
	})
}

func (s *helperServer) handleCaptureSystem(msg proto.Message) {
	p, err := decodeParams[proto.SystemParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid capture.system: %v", err)
		return
	}
	job := s.registerJob(msg.ID, proto.MethodCaptureSystem)
	go s.runCaptureJob(msg.ID, job, captureSpec{
		sampleRate: p.SampleRate,
		frameMS:    p.FrameMS,
		levelHz:    p.LevelHz,
		maxSeconds: p.MaxSeconds,
		systemLoop: true,
	})
}

func (s *helperServer) handleCaptureStop(msg proto.Message) {
	p, err := decodeParams[proto.CaptureStopParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid capture.stop: %v", err)
		return
	}
	job := s.getJob(p.Job)
	if job == nil || (job.method != proto.MethodCaptureStart && job.method != proto.MethodCaptureSystem) {
		s.result(msg.ID, proto.CaptureStopResult{Stopped: false})
		return
	}
	job.requestStop()
	<-job.done
	s.result(msg.ID, proto.CaptureStopResult{Stopped: true})
}

type captureSpec struct {
	devices    []string
	sampleRate int
	frameMS    int
	levelHz    int
	maxSeconds float64
	systemLoop bool
}

func (s *helperServer) runCaptureJob(id string, job *helperJob, spec captureSpec) {
	defer s.unregisterJob(id, job)

	started := time.Now()
	rate := spec.sampleRate
	if rate <= 0 {
		rate = 16000
	}
	frameMS := spec.frameMS
	if frameMS <= 0 {
		frameMS = 100
	}
	levelHz := spec.levelHz
	if levelHz <= 0 {
		levelHz = 20
	}

	devID, devName, devRate, devCh, fellBack, fbReason := resolveCaptureDevice(spec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-job.stop:
			cancel()
		case <-job.cancel:
			cancel()
		case <-ctx.Done():
		}
	}()

	cmd, stdout, err := startAudioStreamCommand(ctx, devID, rate, spec.systemLoop)
	if err != nil {
		s.fail(id, proto.CodeDeviceUnavailable, "start PipeWire capture: %v", err)
		return
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	s.notify(proto.MethodCaptureStarted, proto.CaptureStartedParams{
		Job:              id,
		Device:           devID,
		DeviceName:       devName,
		FellBack:         fellBack,
		FallbackReason:   fbReason,
		DeviceSampleRate: devRate,
		DeviceChannels:   devCh,
		SampleRate:       rate,
		StartMS:          float64(time.Since(started).Microseconds()) / 1000.0,
	})

	frameSamples := rate * frameMS / 1000
	frameBytes := frameSamples * 2
	buf := make([]byte, frameBytes)
	levelInterval := time.Second / time.Duration(max(levelHz, 1))
	lastLevel := time.Time{}

	var (
		seq          int
		totalSamples int
		maxPeakDBFS  = -120.0
		firstFrameMS float64
		reason       = proto.CaptureStopped
	)

	for {
		n, readErr := io.ReadFull(stdout, buf)
		if n > 0 {
			n -= n % 2
		}
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if seq == 0 {
				firstFrameMS = float64(time.Since(started).Microseconds()) / 1000.0
			}
			rms, peak, db := pcmMetrics(chunk)
			if db > maxPeakDBFS {
				maxPeakDBFS = db
			}
			s.notify(proto.MethodCapturePCM, proto.PCMParams{
				Job:    id,
				Seq:    seq,
				Offset: totalSamples,
				Data:   chunk,
				HostMS: s.monotonicMS(),
			})
			seq++
			totalSamples += n / 2

			now := time.Now()
			if lastLevel.IsZero() || now.Sub(lastLevel) >= levelInterval {
				lastLevel = now
				s.notify(proto.MethodCaptureLevel, proto.LevelParams{
					Job:     id,
					Seconds: float64(totalSamples) / float64(rate),
					RMS:     rms,
					Peak:    peak,
				})
			}
			if spec.maxSeconds > 0 && float64(totalSamples)/float64(rate) >= spec.maxSeconds {
				reason = proto.CaptureMaxSeconds
				break
			}
		}
		if readErr != nil {
			if job.cancelled() {
				s.fail(id, proto.CodeCancelled, "capture cancelled")
				return
			}
			if job.stopped() {
				reason = proto.CaptureStopped
			} else if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				reason = proto.CaptureDeviceLost
			}
			break
		}
	}

	if job.cancelled() {
		s.fail(id, proto.CodeCancelled, "capture cancelled")
		return
	}
	s.result(id, proto.CaptureResult{
		Device:       devID,
		Reason:       reason,
		Frames:       seq,
		Samples:      totalSamples,
		Seconds:      float64(totalSamples) / float64(rate),
		Peak:         maxPeakDBFS,
		FirstFrameMS: firstFrameMS,
	})
}

func resolveCaptureDevice(spec captureSpec) (id, name string, rate, ch int, fellBack bool, reason string) {
	if spec.systemLoop {
		id, name, rate, ch = defaultMonitorSource()
		return id, name, rate, ch, false, ""
	}
	sources, defSrc, err := listPipeWireSources()
	if err != nil {
		return "@DEFAULT_SOURCE@", "Default PipeWire Input", 48000, 1, false, ""
	}
	devs := captureDevicesFromSources(sources, defSrc)
	byID := map[string]proto.CaptureDevice{}
	var defDev proto.CaptureDevice
	for _, d := range devs {
		byID[d.ID] = d
		if d.Default {
			defDev = d
		}
	}
	for _, wanted := range spec.devices {
		if d, ok := byID[wanted]; ok {
			return d.ID, d.Name, d.SampleRate, d.Channels, false, ""
		}
	}
	if len(spec.devices) > 0 {
		fellBack = true
		reason = "preferred device unavailable"
	}
	if defDev.ID != "" {
		return defDev.ID, defDev.Name, defDev.SampleRate, defDev.Channels, fellBack, reason
	}
	return "@DEFAULT_SOURCE@", "Default PipeWire Input", 48000, 1, fellBack, reason
}

func startAudioStreamCommand(ctx context.Context, deviceID string, sampleRate int, systemLoop bool) (*exec.Cmd, io.ReadCloser, error) {
	if hasCommand("parec") {
		args := []string{
			"--format=s16le",
			"--channels=1",
			"--rate=" + strconv.Itoa(sampleRate),
			"--latency-msec=40",
		}
		if deviceID != "" {
			args = append(args, "--device="+deviceID)
		}
		cmd := exec.CommandContext(ctx, "parec", args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		return cmd, stdout, nil
	}
	if hasCommand("pw-record") && !systemLoop {
		args := []string{
			"--format=s16",
			"--channels=1",
			"--rate=" + strconv.Itoa(sampleRate),
			"--raw",
		}
		if deviceID != "" && deviceID != "@DEFAULT_SOURCE@" {
			args = append(args, "--target="+deviceID)
		}
		args = append(args, "-")
		cmd := exec.CommandContext(ctx, "pw-record", args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		return cmd, stdout, nil
	}
	return nil, nil, fmt.Errorf("neither parec (pipewire-pulse) nor pw-record is installed")
}
