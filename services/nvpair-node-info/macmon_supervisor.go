// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type macmonConfig struct {
	Paths          []string
	Interval       func() time.Duration
	Paused         func() bool
	NextTransition func() (time.Duration, bool)
	Wake           <-chan struct{}
	BackoffMin     time.Duration
	BackoffMax     time.Duration
	CheckEvery     time.Duration

	// waitBackoff defaults to the context-aware timer in waitMacmon.
	waitBackoff func(context.Context, time.Duration) bool
}

// macmonSupervisor owns one child at a time. Configuration durations must be
// positive, BackoffMax >= BackoffMin, and Interval must be safe for concurrent use.
// Published samples are immutable; readers may retain them across child restarts.
type macmonSupervisor struct {
	cfg macmonConfig

	mu             sync.Mutex
	status         MacmonStatus
	paused         bool
	sample         *macmonSample
	interval       time.Duration
	sampleInterval time.Duration
	started        bool
	lastUsable     time.Time // receipt time for this child's watchdog
}

func newMacmonSupervisor(cfg macmonConfig) *macmonSupervisor {
	cfg.Paths = append([]string(nil), cfg.Paths...)
	if cfg.waitBackoff == nil {
		cfg.waitBackoff = waitMacmon
	}
	return &macmonSupervisor{cfg: cfg, status: MacmonMissing}
}

func (s *macmonSupervisor) Latest() (MacmonStatus, *macmonSample, time.Duration) {
	status, sample, interval, _ := s.LatestState()
	return status, sample, interval
}

func (s *macmonSupervisor) LatestState() (MacmonStatus, *macmonSample, time.Duration, bool) {
	s.mu.Lock()
	status, paused, sample, interval, started := s.status, s.paused, s.sample, s.interval, s.started
	if sample != nil {
		interval = s.sampleInterval
	}
	s.mu.Unlock()
	if !started {
		interval = s.cfg.Interval()
	}
	return status, sample, interval, paused
}

func (s *macmonSupervisor) isPaused() bool {
	return s.cfg.Paused != nil && s.cfg.Paused()
}

func (s *macmonSupervisor) enterPaused() {
	path := s.executable()
	s.mu.Lock()
	defer s.mu.Unlock()
	if path == "" {
		s.status = MacmonMissing
		s.sample = nil
		s.paused = true
		return
	}
	if s.status == MacmonMissing {
		s.status = MacmonAvailable
	}
	s.paused = true
}

// Run blocks until cancellation and does not return until its child has been
// killed, waited, and its output reader has stopped. Call Run only once.
func (s *macmonSupervisor) Run(ctx context.Context) {
	backoff := s.cfg.BackoffMin
	for ctx.Err() == nil {
		if s.isPaused() {
			s.enterPaused()
			if !s.waitWhilePaused(ctx) {
				return
			}
			continue
		}

		path := s.executable()
		if path == "" {
			s.mu.Lock()
			s.status, s.sample, s.paused = MacmonMissing, nil, false
			s.mu.Unlock()
			if !s.waitOrWake(ctx, s.cfg.Interval()) {
				return
			}
			continue
		}

		changed, good := s.runChild(ctx, path, s.cfg.Interval())
		if ctx.Err() != nil {
			return
		}
		if good {
			backoff = s.cfg.BackoffMin
		}
		if changed {
			continue
		}
		s.mu.Lock()
		s.status = MacmonFailed
		s.paused = false
		s.mu.Unlock()
		if !s.cfg.waitBackoff(ctx, backoff) {
			return
		}
		if backoff >= s.cfg.BackoffMax-backoff {
			backoff = s.cfg.BackoffMax
		} else {
			backoff *= 2
		}
	}
}

func (s *macmonSupervisor) executable() string {
	for _, path := range s.cfg.Paths {
		// Never let exec.CommandContext search PATH, even with injected config.
		if !filepath.IsAbs(path) {
			continue
		}
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return path
		}
	}
	return ""
}

// runChild returns whether this was a policy restart and whether any usable
// sample arrived. Only the Run goroutine owns backoff; the scanner owns parsing.
func (s *macmonSupervisor) runChild(ctx context.Context, path string, interval time.Duration) (bool, bool) {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(childCtx, path, "pipe", "-i", strconv.FormatInt(interval.Milliseconds(), 10))
	// Bound exec's output-copy shutdown if a descendant inherits a pipe. The
	// supervised child itself is always killed and reaped before returning.
	cmd.WaitDelay = time.Second
	reader, writer := io.Pipe()
	defer reader.Close()
	cmd.Stdout = writer
	cmd.Stderr = &macmonStderrWriter{}
	if err := cmd.Start(); err != nil {
		writer.Close()
		return false, false
	}
	s.mu.Lock()
	s.interval, s.started = interval, true
	s.lastUsable = time.Now()
	if s.status == MacmonMissing {
		s.status = MacmonFailed
	}
	s.mu.Unlock()

	scanned := make(chan bool, 1)
	go func() {
		good := s.readSamples(reader)
		// On a scanner error, unblock exec's writer and let the owner kill the
		// child. A child that keeps stdout open cannot strand the scanner.
		reader.Close()
		scanned <- good
	}()
	waited := make(chan struct{})
	go func() {
		// Stdout uses an io.Writer, not StdoutPipe: Wait drains exec's copy
		// goroutine before we close the scanner's input, preserving final lines.
		_ = cmd.Wait()
		writer.Close()
		close(waited)
	}()
	stop := func() bool {
		cancel()
		<-waited
		return <-scanned
	}
	timer := time.NewTimer(s.nextCheckDelay(interval))
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.nextCheckDelay(interval))
	}
	for {
		select {
		case <-ctx.Done():
			return false, stop()
		case <-s.cfg.Wake:
			if s.isPaused() || s.cfg.Interval() != interval {
				return true, stop()
			}
			resetTimer()
		case <-timer.C:
			if s.isPaused() || s.cfg.Interval() != interval {
				return true, stop()
			}
			s.mu.Lock()
			stalled := time.Since(s.lastUsable) > 3*interval
			if stalled {
				s.status = MacmonFailed
				s.paused = false
			}
			s.mu.Unlock()
			if stalled {
				return false, stop()
			}
			timer.Reset(s.nextCheckDelay(interval))
		case <-waited:
			return false, <-scanned
		case good := <-scanned:
			// EOF normally follows Wait. Scanner errors can arrive first;
			// terminate the still-running child rather than abandon its pipe.
			cancel()
			<-waited
			return false, good
		}
	}
}

func (s *macmonSupervisor) nextCheckDelay(interval time.Duration) time.Duration {
	s.mu.Lock()
	lastUsable := s.lastUsable
	s.mu.Unlock()

	delay := time.Until(lastUsable.Add(3*interval)) + 5*time.Millisecond
	if s.cfg.NextTransition != nil {
		if d, ok := s.cfg.NextTransition(); ok {
			if td := d + 10*time.Millisecond; td < delay {
				delay = td
			}
		}
	}
	if s.cfg.CheckEvery > 0 && s.cfg.CheckEvery < delay {
		delay = s.cfg.CheckEvery
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	return delay
}

func (s *macmonSupervisor) waitWhilePaused(ctx context.Context) bool {
	if s.cfg.Wake != nil {
		if !s.isPaused() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.cfg.Wake:
			return true
		}
	}
	delay := s.cfg.CheckEvery
	if delay <= 0 {
		delay = s.cfg.Interval()
	}
	return waitMacmon(ctx, delay)
}

func (s *macmonSupervisor) waitOrWake(ctx context.Context, delay time.Duration) bool {
	if s.cfg.Wake == nil {
		return waitMacmon(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	case <-s.cfg.Wake:
		return true
	}
}

func (s *macmonSupervisor) readSamples(reader io.Reader) bool {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	good := false
	for scanner.Scan() {
		sample, ok := parseMacmonLine(scanner.Bytes())
		s.mu.Lock()
		if ok {
			sample.SampledAt = time.Now()
			s.lastUsable = sample.SampledAt
			s.status, s.sample = MacmonAvailable, &sample
			s.sampleInterval = s.interval
			s.paused = false
			good = true
		} else {
			s.status = MacmonFailed
			s.paused = false
		}
		s.mu.Unlock()
	}
	return good
}

func waitMacmon(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

const macmonStderrLimit = 4096

// Each child owns one writer, used only by exec's stderr-copy goroutine.
type macmonStderrWriter struct {
	logged    int
	truncated bool
}

func (w *macmonStderrWriter) Write(data []byte) (int, error) {
	logger := slog.Default()
	if w.truncated || !logger.Enabled(context.Background(), slog.LevelDebug) {
		return len(data), nil
	}
	n := min(len(data), macmonStderrLimit-w.logged)
	if n > 0 {
		logger.Debug("macmon stderr", "output", string(data[:n]))
		w.logged += n
	}
	if len(data) > n {
		logger.Debug("macmon stderr truncated", "limit", macmonStderrLimit)
		w.truncated = true
	}
	return len(data), nil
}
