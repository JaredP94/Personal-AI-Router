// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

// content is what an installer writes: a plain file, or with the "serving"
// flag a script that runs the test binary as the engine.
func (o opEnv) content(engine, plain string) string {
	if !o.flag("serving") {
		return plain
	}
	exe, err := os.Executable()
	if err != nil {
		panic("no executable")
	}
	return "#!/bin/sh\nexec '" + exe + "' -test.run='^TestInstallOpEngine$' -- engine " + engine + " \"$@\"\n"
}

// parent stands for the broker's start grant.
func (f *opFix) parent(_ context.Context, method string, req settings.Request, _ string) (json.RawMessage, error) {
	f.observe(method + "-" + req.Engine)
	if f.hook != nil {
		f.hook(method, req.Engine)
	}
	if f.flag("refuse-" + method) {
		return nil, errors.New("refused")
	}
	return json.RawMessage(`"grant"`), nil
}

// TestInstallOpEngine is a fake engine, or its control command.
func TestInstallOpEngine(t *testing.T) {
	args := flag.Args()
	if len(args) < 3 || args[0] != "engine" {
		return
	}
	env := opEnv{base: os.Getenv("INSTALLOP_BASE"), ctl: os.Getenv("INSTALLOP_CTL")}
	name := args[1]
	stopped := env.ctl + "/stopped-" + name
	switch args[2] {
	case "stop":
		env.observe("stopcmd-" + name)
		if env.flag("stopfail") {
			os.Exit(1)
		}
		env.set("stopped-" + name)
		return
	case "start":
		env.observe("startcmd-" + name)
		_ = os.Remove(stopped)
		cmd := exec.Command(os.Args[0], "-test.run=^TestInstallOpEngine$", "--", "engine", name, args[3])
		if err := cmd.Start(); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	env.observe("serve-" + name)
	if env.flag("crash-" + name) {
		os.Exit(1)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+args[2])
	if err != nil {
		os.Exit(3)
	}
	go func() {
		_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if env.flag("unready-" + name) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !env.flag("quit") && exists(env.ctl) && !exists(stopped) && time.Now().Before(deadline) {
		select {
		case <-signals:
			env.observe("signal-" + name)
			for env.flag("slow-stop") && !env.flag("release-stop") && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}
			os.Exit(0)
		case <-time.After(5 * time.Millisecond):
		}
	}
	os.Exit(0)
}

// TestInstallOpPeer is a second manager that runs one operation.
func TestInstallOpPeer(t *testing.T) {
	args := flag.Args()
	if len(args) != 3 || args[0] != "peer" {
		return
	}
	op, engine := args[1], args[2]
	f := &opFix{t: t, opEnv: opEnv{root: os.Getenv("INSTALLOP_ROOT"), base: os.Getenv("INSTALLOP_BASE"), ctl: os.Getenv("INSTALLOP_CTL"),
		apps: os.Getenv("INSTALLOP_APPS"), home: os.Getenv("HOME"), models: os.Getenv("INSTALLOP_MODELS")}}
	f.load()
	var err error
	switch op {
	case "hold":
		held := f.lock(engine)
		f.set("held")
		for deadline := time.Now().Add(10 * time.Second); !f.flag("release") && time.Now().Before(deadline); {
			time.Sleep(2 * time.Millisecond)
		}
		err = held.Close()
	case "stop":
		err = f.e.stopOp(engine)
	case "start":
		err = f.e.startOp(context.Background(), engine, startOpts{})
	case "install":
		err = f.e.installStartOp(context.Background(), engine, false, startOpts{})
	case "start-stop":
		// Killed between the saved OFF and the signal.
		installOpPoint = func(p string) {
			if p == "stopping" {
				f.set("at")
				time.Sleep(30 * time.Second)
				os.Exit(4)
			}
		}
		if err = f.e.startOp(context.Background(), engine, startOpts{}); err == nil {
			err = f.e.stopOp(engine)
		}
	}
	if errors.Is(err, enginecoord.ErrBusy) {
		os.Exit(peerExitBusy)
	}
	if err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}

const peerExitBusy = 6

func (f *opFix) peer(op, engine string) *exec.Cmd {
	f.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallOpPeer$", "--", "peer", op, engine)
	if err := cmd.Start(); err != nil {
		f.t.Fatal("start peer")
	}
	f.t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	return cmd
}

// newLifeFix is a fixture whose installed engines really serve.
func newLifeFix(t *testing.T) *opFix {
	t.Helper()
	f := newOpFix(t)
	f.set("serving")
	f.archive = fixtureArchive(map[string]string{"llama-server": f.content("llamacpp", "")})
	f.writeManifests()
	f.load()
	t.Cleanup(func() {
		f.set("quit")
		for _, engine := range allEngines {
			awaitOp(t, engine+" to end", func() bool { return !f.serving(engine) })
		}
	})
	return f
}

func (f *opFix) serving(engine string) bool {
	c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(f.ports[engine]))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func (f *opFix) state(engine string) *engineState {
	f.t.Helper()
	st, err := f.e.state(engine)
	if err != nil {
		f.t.Fatal("state")
	}
	return st
}

// ready installs engine, then forgets what was seen.
func (f *opFix) ready(engine string) {
	f.t.Helper()
	if err := f.install(engine); err != nil {
		f.t.Fatalf("install: %s", plain(err))
	}
	f.forget()
}

func (f *opFix) forget() { _ = os.Remove(f.ctl + "/seen") }

func (f *opFix) want(engine, intent string) {
	f.t.Helper()
	if err := writeDesiredIntent(f.base, engine, intent == "on"); err != nil {
		f.t.Fatal("save intent")
	}
}

// free checks that both locks can be taken again.
func (f *opFix) free(engine string) {
	f.t.Helper()
	st := f.state(engine)
	if !st.opMu.TryLock() {
		f.t.Fatal("L1 the operation lock is still held")
	}
	st.opMu.Unlock()
	f.lock(engine).Close()
}

// saved is the intent store byte for byte.
func (f *opFix) saved() string { return content(f.base + "/engine-state.json") }

// calls reports whether a vendor command or an engine ran.
func (f *opFix) ran() bool {
	s := f.seen()
	return strings.Contains(s, "cmd-") || strings.Contains(s, "serve-") || strings.Contains(s, "download-")
}

var startingOps = map[string]func(f *opFix, engine string) error{
	"start": func(f *opFix, engine string) error {
		return f.e.startOp(context.Background(), engine, startOpts{})
	},
	"restart": func(f *opFix, engine string) error { return f.e.restartOp(context.Background(), engine) },
	"restore": func(f *opFix, engine string) error { return f.e.restoreOp(context.Background(), engine) },
	"install-start": func(f *opFix, engine string) error {
		return f.e.installStartOp(context.Background(), engine, true, startOpts{})
	},
}

func TestLifecycleStart(t *testing.T) {
	for _, engine := range allEngines {
		t.Run(engine, func(t *testing.T) {
			f := newLifeFix(t)
			f.ready(engine)
			err := f.e.startOp(context.Background(), engine, startOpts{})
			if err != nil || !f.serving(engine) || f.intent(engine) != "on" {
				t.Fatalf("S1 %s %s", f.intent(engine), plain(err))
			}
			f.free(engine)
		})
	}
	t.Run("failed", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.set("crash-ollama")
		if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err == nil || f.intent("ollama") != "unknown" {
			t.Fatalf("S2 %s %s", f.intent("ollama"), plain(err))
		}
		f.free("ollama")
	})
	t.Run("intent-not-saved", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		if fixtureWrite(f.base+"/engine-state.json", "damaged") != nil {
			t.Fatal("fixture")
		}
		err := f.e.startOp(context.Background(), "ollama", startOpts{})
		if err == nil || !f.serving("ollama") || f.saved() != "damaged" {
			t.Fatalf("S3 %s", plain(err))
		}
		f.free("ollama")
	})
}

// block leaves engine with an unfinished or unreadable record.
func (f *opFix) block(engine, how string) {
	f.t.Helper()
	switch how {
	case "this-boot":
		f.unfinished(engine)
	case "earlier-boot":
		f.unfinished(engine)
		f.earlierBoot(engine)
	default:
		f.unfinished(engine)
		if os.WriteFile(f.base+"/engine-operation-"+engine+".json", []byte("damaged"), 0o600) != nil {
			f.t.Fatal("fixture")
		}
	}
}

func TestLifecycleBlockedStartsNothing(t *testing.T) {
	for _, engine := range allEngines {
		// Installed once: a blocked operation changes nothing but the record.
		shared := newLifeFix(t)
		shared.ready(engine)
		path := shared.base + "/engine-operation-" + engine + ".json"
		finished := content(path)
		for _, how := range []string{"this-boot", "earlier-boot", "unreadable"} {
			t.Run(engine+"-"+how, func(t *testing.T) {
				sub := *shared
				f := &sub
				f.t = t
				if os.WriteFile(path, []byte(finished), 0o600) != nil {
					t.Fatal("restore the record")
				}
				f.load() // a manager that has not looked at the engine
				f.forget()
				f.want(engine, "on")
				f.block(engine, how)
				var probes atomic.Int32
				l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.ports[engine]))
				if err != nil {
					t.Fatal("cannot listen")
				}
				t.Cleanup(func() { _ = l.Close() })
				go func() {
					for c, err := l.Accept(); err == nil; c, err = l.Accept() {
						probes.Add(1)
						_ = c.Close()
					}
				}()
				before := snapshot(f.dir(engine))
				for name, op := range startingOps {
					if name == "install-start" && how == "earlier-boot" {
						continue
					}
					err := op(f, engine)
					why := enginecoord.ErrUnfinished
					if how == "unreadable" {
						why = enginecoord.ErrUncertain
					}
					if !errors.Is(err, why) || errors.Is(err, enginecoord.ErrBusy) {
						t.Fatalf("U1 %s %s", name, plain(err))
					}
					f.st0(engine, name)
				}
				_ = l.Close()
				if probes.Load() != 0 || f.ran() || f.intent(engine) != "on" || snapshot(f.dir(engine)) != before {
					t.Fatalf("U3 %d %s", probes.Load(), f.seen())
				}
			})
		}
	}
}

// st0 checks that nothing was detected, adopted or started, and the locks are free.
func (f *opFix) st0(engine, name string) {
	f.t.Helper()
	st := f.state(engine)
	st.mu.Lock()
	touched := st.running || st.adopted || st.proc != nil || st.binPath != ""
	st.mu.Unlock()
	if touched {
		f.t.Fatalf("U2 %s touched the engine", name)
	}
	st.lockOperation()
	st.unlockOperation()
	if held, err := enginecoord.TryLock(f.base, mustResource(engine)); err != nil {
		f.t.Fatalf("L2 %s %s", name, plain(err))
	} else {
		_ = held.Close()
	}
}

func mustResource(engine string) enginecoord.Resource {
	resource, err := engineResource(engine)
	if err != nil {
		panic("unknown engine")
	}
	return resource
}

func TestLifecycleInstallStartAfterEarlierBoot(t *testing.T) {
	for _, engine := range []string{"ollama", "llamacpp"} {
		t.Run(engine, func(t *testing.T) {
			f := newLifeFix(t)
			f.half(engine)
			f.earlierBoot(engine)
			err := f.e.installStartOp(context.Background(), engine, true, startOpts{})
			if err != nil || f.phase(engine) != "finished" || !f.serving(engine) || f.intent(engine) != "on" {
				t.Fatalf("U4 %s %s %s", f.phase(engine), f.intent(engine), plain(err))
			}
			f.free(engine)
		})
	}
}

// started installs and starts engine.
func (f *opFix) started(engine string) {
	f.t.Helper()
	f.ready(engine)
	if err := f.e.startOp(context.Background(), engine, startOpts{}); err != nil || !f.serving(engine) {
		f.t.Fatalf("start: %s", plain(err))
	}
	f.forget()
}

// orphan installs engine, makes its binary a real program, runs it as a manager
// that died would have left it, and adopts it. The channel closes when it ends.
func (f *opFix) orphan(engine string) <-chan struct{} {
	f.t.Helper()
	f.ready(engine)
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	data, err := os.ReadFile(exe)
	bin := f.dir(engine) + "/Ollama.app/bin/ollama"
	if err != nil || os.Remove(bin) != nil || os.WriteFile(bin, data, 0o700) != nil {
		f.t.Fatal("copy the engine")
	}
	cmd := exec.Command(bin, "-test.run=^TestInstallOpEngine$", "--", "engine", engine, strconv.Itoa(f.ports[engine]))
	// Its own group, as a manager starts it: a stop signals the group.
	configureSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		f.t.Fatal("start orphan")
	}
	// Reaped at once: an unreaped child still counts as alive.
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	f.t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
	awaitOp(f.t, "the orphan", func() bool { return f.serving(engine) })
	if err := f.e.startOp(context.Background(), engine, startOpts{}); err != nil {
		f.t.Fatalf("adopt: %s", plain(err))
	}
	st := f.state(engine)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.adopted || st.proc != nil {
		f.t.Fatal("not adopted")
	}
	f.forget()
	return ended
}

// external starts an engine that no manager owns, and adopts it.
func (f *opFix) external(engine string) {
	f.t.Helper()
	f.ready(engine)
	st := f.state(engine)
	_, _ = f.e.Detect(engine)
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallOpEngine$", "--", "engine", engine, strconv.Itoa(f.ports[engine]))
	// Its own group, as a manager starts it: a stop signals the group.
	configureSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		f.t.Fatal("start external")
	}
	f.t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	awaitOp(f.t, "the external engine", func() bool { return f.serving(engine) })
	if err := f.e.Start(context.Background(), engine); err != nil {
		f.t.Fatalf("adopt: %s", plain(err))
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.adopted || st.proc != nil {
		f.t.Fatal("not adopted")
	}
	f.forget()
}

func TestLifecycleStop(t *testing.T) {
	for _, engine := range []string{"ollama", "lmstudio"} {
		t.Run(engine, func(t *testing.T) {
			f := newLifeFix(t)
			f.started(engine)
			err := f.e.stopOp(engine)
			awaitOp(t, "the engine to end", func() bool { return !f.serving(engine) })
			step := map[string]string{"ollama": "signal-", "lmstudio": "stopcmd-"}[engine]
			if err != nil || f.intent(engine) != "off" || !strings.Contains(f.seen(), step+engine+" record=finished intent=off") {
				t.Fatalf("P1 %s %s", f.seen(), plain(err))
			}
			f.free(engine)
		})
	}
	t.Run("off-not-saved", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		if os.WriteFile(f.base+"/engine-state.json", []byte("damaged"), 0o600) != nil {
			t.Fatal("fixture")
		}
		err := f.e.stopOp("ollama")
		awaitOp(t, "the engine to end", func() bool { return !f.serving("ollama") })
		if err == nil || !strings.Contains(f.seen(), "signal-ollama") || f.saved() != "damaged" {
			t.Fatalf("P2 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("foreign", func(t *testing.T) {
		f := newLifeFix(t)
		f.listen("ollama", 200)
		if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err != nil {
			t.Fatalf("P3 adopt: %s", plain(err))
		}
		err := f.e.stopOp("ollama")
		if err == nil || !strings.Contains(err.Error(), "external management") || f.intent("ollama") != "off" || !f.serving("ollama") {
			t.Fatalf("P3 %s %s", f.intent("ollama"), plain(err))
		}
		f.free("ollama")
	})
	t.Run("blocked-own", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.unfinished("ollama")
		err := f.e.stopOp("ollama")
		if !errors.Is(err, enginecoord.ErrUnfinished) || f.serving("ollama") || f.intent("ollama") != "off" || f.phase("ollama") != "effects" {
			t.Fatalf("P4 %s %t %s", f.intent("ollama"), f.serving("ollama"), plain(err))
		}
		f.free("ollama")
	})
	t.Run("blocked-adopted", func(t *testing.T) {
		f := newLifeFix(t)
		f.external("lmstudio")
		f.unfinished("lmstudio")
		err := f.e.stopOp("lmstudio")
		if !errors.Is(err, enginecoord.ErrUnfinished) || !f.serving("lmstudio") || f.ran() || f.intent("lmstudio") != "off" {
			t.Fatalf("P5 %s %s %s", f.intent("lmstudio"), f.seen(), plain(err))
		}
		if status, err := f.e.Status("lmstudio"); err != nil || !status.Running {
			t.Fatalf("P10 an adopted service was forgotten %s", plain(err))
		}
		f.free("lmstudio")
	})
	t.Run("unreadable-own", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.block("ollama", "unreadable")
		err := f.e.stopOp("ollama")
		if !errors.Is(err, enginecoord.ErrUncertain) || f.serving("ollama") || f.intent("ollama") != "off" {
			t.Fatalf("P11 %s %t %s", f.intent("ollama"), f.serving("ollama"), plain(err))
		}
		// The record cannot be opened, so only the lock is checked.
		held, lockErr := enginecoord.TryLock(f.base, mustResource("ollama"))
		if lockErr != nil {
			t.Fatalf("P11 the engine lock is still held: %s", plain(lockErr))
		}
		held.Close()
	})
	t.Run("unreadable-adopted", func(t *testing.T) {
		f := newLifeFix(t)
		f.external("lmstudio")
		f.block("lmstudio", "unreadable")
		err := f.e.stopOp("lmstudio")
		if !errors.Is(err, enginecoord.ErrUncertain) || !f.serving("lmstudio") || f.ran() || f.intent("lmstudio") != "off" {
			t.Fatalf("P12 %s %s %s", f.intent("lmstudio"), f.seen(), plain(err))
		}
	})
	// A PAIR orphan is the managed binary itself, so it is reclaimed by its port.
	// With no tool to name the port's owner, Stop has to refuse it.
	t.Run("orphan", func(t *testing.T) {
		lookup := portLookupTool()
		if !lookup && runtime.GOOS == "darwin" {
			t.Fatal("P13 no tool to look up a port")
		}
		f := newLifeFix(t)
		ended := f.orphan("ollama")
		err := f.e.stopOp("ollama")
		if lookup {
			if err != nil || f.serving("ollama") || !strings.Contains(f.seen(), "signal-ollama record=finished intent=off") {
				t.Fatalf("P13 %s %s", f.seen(), plain(err))
			}
		} else {
			if err == nil || !strings.Contains(err.Error(), "running under external management") || f.intent("ollama") != "off" || !f.serving("ollama") {
				t.Fatalf("P14 %s %s %s", f.intent("ollama"), f.seen(), plain(err))
			}
			f.set("stopped-ollama")
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("P15 the orphan did not end")
			}
			if strings.Contains(f.seen(), "signal-") {
				t.Fatalf("P16 %s", f.seen())
			}
		}
		f.free("ollama")
	})
	t.Run("blocked-not-running", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.unfinished("ollama")
		f.listen("ollama", 200)
		err := f.e.stopOp("ollama")
		status, statusErr := f.e.Status("ollama")
		if !errors.Is(err, enginecoord.ErrUnfinished) || statusErr != nil || status.Running {
			t.Fatalf("P9 running=%t %s", status.Running, plain(err))
		}
		f.free("ollama")
	})
	t.Run("blocked-command", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("lmstudio")
		f.unfinished("lmstudio")
		err := f.e.stopOp("lmstudio")
		if !errors.Is(err, enginecoord.ErrUnfinished) || !f.serving("lmstudio") || f.ran() || f.intent("lmstudio") != "off" {
			t.Fatalf("P6 %s %s %s", f.intent("lmstudio"), f.seen(), plain(err))
		}
		f.free("lmstudio")
	})
	t.Run("killed-before-signal", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		cmd := f.peer("start-stop", "ollama")
		awaitOp(t, "the peer at the saved OFF", func() bool { return f.flag("at") })
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if f.intent("ollama") != "off" || !f.serving("ollama") || strings.Contains(f.seen(), "signal-") {
			t.Fatalf("P7 %s %s", f.intent("ollama"), f.seen())
		}
		f.set("stopped-ollama")
		awaitOp(t, "the orphan to end", func() bool { return !f.serving("ollama") })
		f.forget()
		if err := f.e.restoreAllOp(context.Background()); err != nil || f.ran() || f.serving("ollama") {
			t.Fatalf("P8 %s %s", f.seen(), plain(err))
		}
	})
}

func TestLifecycleRestart(t *testing.T) {
	t.Run("restarts", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.want("ollama", "off")
		err := f.e.restartOp(context.Background(), "ollama")
		if err != nil || !f.serving("ollama") || f.intent("ollama") != "on" || !strings.Contains(f.seen(), "signal-ollama record=finished intent=off") || !strings.Contains(f.seen(), "serve-ollama") {
			t.Fatalf("T1 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("blocked", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.unfinished("ollama")
		err := f.e.restartOp(context.Background(), "ollama")
		if !errors.Is(err, enginecoord.ErrUnfinished) || !f.serving("ollama") || strings.Contains(f.seen(), "signal-") {
			t.Fatalf("T2 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	for _, intent := range []string{"on", "off"} {
		t.Run("start-fails-"+intent, func(t *testing.T) {
			f := newLifeFix(t)
			f.started("ollama")
			f.want("ollama", intent)
			before := f.saved()
			f.set("crash-ollama")
			err := f.e.restartOp(context.Background(), "ollama")
			if err == nil || f.serving("ollama") || f.saved() != before {
				t.Fatalf("T3 %s %s", f.intent("ollama"), plain(err))
			}
			f.free("ollama")
		})
	}
}

func TestLifecycleRestore(t *testing.T) {
	t.Run("on", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.ready("lmstudio")
		f.want("ollama", "on")
		f.want("lmstudio", "off")
		before := f.saved()
		err := f.e.restoreAllOp(context.Background())
		if err != nil || !f.serving("ollama") || f.serving("lmstudio") || f.saved() != before {
			t.Fatalf("R1 %s %s", f.seen(), plain(err))
		}
		if strings.Contains(f.seen(), "prepare-start-lmstudio") || strings.Contains(f.seen(), "prepare-start-omlx") || strings.Contains(f.seen(), "prepare-start-llamacpp") {
			t.Fatalf("R2 %s", f.seen())
		}
		f.free("ollama")
		f.free("lmstudio")
	})
	t.Run("excluded", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.want("ollama", "on")
		if err := f.e.restoreAllOp(context.Background(), "ollama"); err != nil || f.ran() {
			t.Fatalf("R3 %s %s", f.seen(), plain(err))
		}
	})
	t.Run("missing", func(t *testing.T) {
		f := newLifeFix(t)
		f.want("ollama", "on")
		before := f.saved()
		if err := f.e.restoreAllOp(context.Background()); err != nil || f.ran() || f.saved() != before {
			t.Fatalf("R4 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("one-blocked", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.ready("lmstudio")
		f.want("ollama", "on")
		f.want("lmstudio", "on")
		f.unfinished("lmstudio")
		err := f.e.restoreAllOp(context.Background())
		if !errors.Is(err, enginecoord.ErrUnfinished) || !strings.Contains(err.Error(), "restore lmstudio") || !f.serving("ollama") || f.serving("lmstudio") {
			t.Fatalf("R5 %s %s", f.seen(), plain(err))
		}
	})
	t.Run("damaged", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		if fixtureWrite(f.base+"/engine-state.json", "damaged") != nil {
			t.Fatal("fixture")
		}
		err := f.e.restoreAllOp(context.Background())
		if err == nil || !strings.Contains(err.Error(), "restore ollama") || f.ran() || f.serving("ollama") || f.saved() != "damaged" {
			t.Fatalf("R6 %s %s", f.seen(), plain(err))
		}
	})
	// The store is damaged after the first read said ON.
	t.Run("damaged-while-waiting", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.want("ollama", "on")
		f.hook = func(method, _ string) {
			if method == "prepare-start" {
				_ = os.WriteFile(f.base+"/engine-state.json", []byte("damaged"), 0o600)
			}
		}
		err := f.e.restoreOp(context.Background(), "ollama")
		if err == nil || f.ran() || f.serving("ollama") || f.saved() != "damaged" {
			t.Fatalf("R7 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("off-while-waiting", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.want("ollama", "on")
		f.hook = func(method, _ string) {
			if method == "prepare-start" {
				if err := f.peer("stop", "ollama").Wait(); err != nil {
					t.Error("the second manager could not stop")
				}
			}
		}
		err := f.e.restoreOp(context.Background(), "ollama")
		if err != nil || f.ran() || f.serving("ollama") || f.intent("ollama") != "off" {
			t.Fatalf("R8 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
}

// While one manager installs, every operation of another on that engine is busy.
func TestLifecycleTwoProcesses(t *testing.T) {
	f := newLifeFix(t)
	f.ready("lmstudio")
	f.want("ollama", "on")
	f.set("hang-ollama")
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallOpManager$", "--", "manager", "install", "ollama", "none")
	if err := cmd.Start(); err != nil {
		t.Fatal("start manager")
	}
	t.Cleanup(func() { f.set("release"); _, _ = cmd.Process.Wait() })
	awaitOp(t, "the installer", func() bool { return f.flag("started") })
	f.forget()
	state := func() string {
		return snapshot(f.dir("ollama")) + f.saved() + content(f.base+"/engine-operation-ollama.json")
	}
	before := state()
	ops := map[string]func(*opFix, string) error{
		"stop":      func(f *opFix, engine string) error { return f.e.stopOp(engine) },
		"uninstall": func(f *opFix, engine string) error { return f.e.uninstallHeldOp(context.Background(), engine) },
	}
	for name, op := range startingOps {
		ops[name] = op
	}
	for name, op := range ops {
		if err := op(f, "ollama"); !errors.Is(err, enginecoord.ErrBusy) {
			t.Fatalf("B1 %s %s", name, plain(err))
		}
		st := f.state("ollama")
		st.lockOperation()
		touched := st.running || st.adopted || st.proc != nil || st.binPath != ""
		st.unlockOperation()
		if touched || f.ran() || state() != before {
			t.Fatalf("B2 %s %s", name, f.seen())
		}
	}
	if err := f.e.startOp(context.Background(), "lmstudio", startOpts{}); err != nil || !f.serving("lmstudio") {
		t.Fatalf("B3 %s", plain(err))
	}
	f.set("release")
	_ = cmd.Wait()
	f.free("ollama")
}

func TestLifecycleUninstall(t *testing.T) {
	f := newLifeFix(t)
	f.ready("ollama")
	err := f.e.uninstallHeldOp(context.Background(), "ollama")
	if err != nil || exists(f.dir("ollama")+"/Ollama.app/bin/ollama") || f.phase("ollama") != "finished" {
		t.Fatalf("N1 %s %s", f.phase("ollama"), plain(err))
	}
	f.free("ollama")
}

func TestLifecycleInstallStart(t *testing.T) {
	for _, engine := range allEngines {
		t.Run(engine, func(t *testing.T) {
			f := newLifeFix(t)
			// The engine lock is one hold from the download to the start.
			locked := map[string]bool{}
			check := func(at string) {
				held, err := enginecoord.TryLock(f.base, mustResource(engine))
				if err == nil {
					_ = held.Close()
				}
				locked[at] = errors.Is(err, enginecoord.ErrBusy)
			}
			f.serve = func(http.ResponseWriter, string) bool { check("download"); return false }
			f.hook = func(method, _ string) {
				if method == "authorize-start" {
					check(method)
				}
			}
			at("finished", func() { check("finished") })
			err := f.e.installStartOp(context.Background(), engine, true, startOpts{})
			if err != nil || !f.serving(engine) || f.intent(engine) != "on" || f.phase(engine) != "finished" {
				t.Fatalf("I1 %s %s %s", f.phase(engine), f.intent(engine), plain(err))
			}
			if !locked["download"] || !locked["finished"] || !locked["authorize-start"] {
				t.Fatalf("I2 %v", locked)
			}
			f.free(engine)
		})
	}
	t.Run("without-start", func(t *testing.T) {
		f := newLifeFix(t)
		f.want("ollama", "off")
		before := f.saved()
		err := f.e.installStartOp(context.Background(), "ollama", false, startOpts{})
		if err != nil || f.phase("ollama") != "finished" || f.saved() != before || strings.Contains(f.seen(), "serve-") || strings.Contains(f.seen(), "prepare-start") {
			t.Fatalf("I3 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("install-fails", func(t *testing.T) {
		f := newLifeFix(t)
		f.set("fail-ollama")
		err := f.e.installStartOp(context.Background(), "ollama", true, startOpts{})
		if err == nil || strings.Contains(f.seen(), "serve-") || f.intent("ollama") != "unknown" {
			t.Fatalf("I4 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("install-cancelled", func(t *testing.T) {
		f := newLifeFix(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		at("downloaded", cancel)
		err := f.e.installStartOp(ctx, "ollama", true, startOpts{})
		if !errors.Is(err, context.Canceled) || f.ran() && strings.Contains(f.seen(), "serve-") || f.intent("ollama") != "unknown" {
			t.Fatalf("I5 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("cancelled-while-installing", func(t *testing.T) {
		f := newLifeFix(t)
		f.want("ollama", "off")
		before := f.saved()
		f.set("hang-ollama")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- f.e.installStartOp(ctx, "ollama", true, startOpts{}) }()
		awaitOp(t, "the installer", func() bool { return f.flag("started") || len(done) == 1 })
		during := f.phase("ollama")
		cancel()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("I9 did not return")
		}
		// A killed installer reports its exit status, not the cancellation.
		if during != "effects" || err == nil || f.phase("ollama") != "finished" ||
			exists(f.dir("ollama")+"/Ollama.app/bin") || exists(f.dir("ollama")+"/Ollama.app/lib") || exists(installMarkerPath(f.dir("ollama"))) ||
			strings.Contains(f.seen(), "serve-") || f.saved() != before {
			t.Fatalf("I10 %s %s %s", during, f.phase("ollama"), plain(err))
		}
		f.free("ollama")
	})
	for name, how := range map[string]string{"start-fails": "crash-ollama", "start-cancelled": "unready-ollama"} {
		t.Run(name, func(t *testing.T) {
			f := newLifeFix(t)
			f.set(how)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.e.installStartOp(ctx, "ollama", true, startOpts{}) }()
			var err error
			if how == "unready-ollama" {
				awaitOp(t, "the engine", func() bool { return strings.Contains(f.seen(), "serve-ollama") || len(done) == 1 })
				cancel()
			}
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("I6 did not return")
			}
			if err == nil || !strings.Contains(err.Error(), "installed") || f.phase("ollama") != "finished" || f.intent("ollama") != "unknown" ||
				!exists(f.dir("ollama")+"/Ollama.app/bin/ollama") || f.serving("ollama") {
				t.Fatalf("I6 %s %s %s", f.phase("ollama"), f.intent("ollama"), plain(err))
			}
			f.free("ollama")
		})
	}
	t.Run("grant-refused-before", func(t *testing.T) {
		f := newLifeFix(t)
		f.set("refuse-prepare-start")
		err := f.e.installStartOp(context.Background(), "ollama", true, startOpts{})
		if err == nil || f.ran() || f.phase("ollama") != "none" || exists(f.dir("ollama")) {
			t.Fatalf("I7 %s %s", f.seen(), plain(err))
		}
		f.free("ollama")
	})
	t.Run("grant-refused-after", func(t *testing.T) {
		f := newLifeFix(t)
		f.set("refuse-authorize-start")
		err := f.e.installStartOp(context.Background(), "ollama", true, startOpts{})
		if err == nil || !strings.Contains(err.Error(), "was installed, but its start did not complete") || f.phase("ollama") != "finished" || f.intent("ollama") != "unknown" || strings.Contains(f.seen(), "serve-") {
			t.Fatalf("I8 %s %s", f.phase("ollama"), plain(err))
		}
		f.free("ollama")
	})
}

// swept runs shutdownOp with a bound.
func (f *opFix) swept() {
	f.t.Helper()
	done := make(chan struct{})
	go func() { f.e.shutdownOp(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		f.t.Fatal("H0 shutdown did not return")
	}
}

func (f *opFix) down(engine, step string) {
	f.t.Helper()
	awaitOp(f.t, step+": the engine to end", func() bool { return !f.serving(engine) })
}

func TestLifecycleShutdown(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.started("lmstudio")
		before := f.saved()
		f.swept()
		if f.serving("ollama") || f.serving("lmstudio") || f.saved() != before {
			t.Fatalf("H1 %t %t", f.serving("ollama"), f.serving("lmstudio"))
		}
		f.free("ollama")
		f.free("lmstudio")
	})
	t.Run("during-start", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.want("ollama", "off")
		f.set("unready-ollama")
		before := f.saved()
		done := make(chan error, 1)
		go func() { done <- f.e.startOp(context.Background(), "ollama", startOpts{}) }()
		awaitOp(t, "the engine", func() bool { return f.serving("ollama") || len(done) == 1 })
		f.swept()
		if err := <-done; !errors.Is(err, context.Canceled) || f.serving("ollama") || f.saved() != before {
			t.Fatalf("H2 %s", plain(err))
		}
		f.free("ollama")
	})
	t.Run("lock-held-elsewhere", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.external("lmstudio")
		before := f.saved()
		ollama, lms := f.peer("hold", "ollama"), (*exec.Cmd)(nil)
		awaitOp(t, "the first holder", func() bool { return f.flag("held") })
		_ = os.Remove(f.ctl + "/held")
		lms = f.peer("hold", "lmstudio")
		awaitOp(t, "the second holder", func() bool { return f.flag("held") })
		f.swept()
		if f.serving("ollama") || !f.serving("lmstudio") || f.ran() && strings.Contains(f.seen(), "stopcmd-") || f.saved() != before {
			t.Fatalf("H3 %t %t %s", f.serving("ollama"), f.serving("lmstudio"), f.seen())
		}
		f.set("release")
		_ = ollama.Wait()
		_ = lms.Wait()
		f.free("ollama")
		f.free("lmstudio")
	})
	t.Run("unfinished", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.external("lmstudio")
		f.unfinished("ollama")
		f.unfinished("lmstudio")
		before := f.saved()
		f.swept()
		if f.serving("ollama") || !f.serving("lmstudio") || strings.Contains(f.seen(), "stopcmd-") || f.saved() != before {
			t.Fatalf("H4 %t %t %s", f.serving("ollama"), f.serving("lmstudio"), f.seen())
		}
		f.free("ollama")
		f.free("lmstudio")
	})
	t.Run("retried-after-release", func(t *testing.T) {
		f := newLifeFix(t)
		f.external("lmstudio")
		holder := f.peer("hold", "lmstudio")
		awaitOp(t, "the holder", func() bool { return f.flag("held") })
		f.swept()
		if !f.serving("lmstudio") || strings.Contains(f.seen(), "stopcmd-") {
			t.Fatalf("H7 %s", f.seen())
		}
		f.set("release")
		_ = holder.Wait()
		f.swept()
		if f.serving("lmstudio") {
			t.Fatalf("H8 the second caller did not stop it %s", f.seen())
		}
		f.free("lmstudio")
	})
	t.Run("orphan-retried-after-release", func(t *testing.T) {
		lookup := portLookupTool()
		if !lookup && runtime.GOOS == "darwin" {
			t.Fatal("S1 no tool to look up a port")
		}
		f := newLifeFix(t)
		ended := f.orphan("ollama")
		holder := f.peer("hold", "ollama")
		awaitOp(t, "the holder", func() bool { return f.flag("held") })
		f.swept()
		if !f.serving("ollama") || strings.Contains(f.seen(), "signal-ollama") {
			t.Fatalf("S1 first sweep %s", f.seen())
		}
		f.set("release")
		_ = holder.Wait()
		f.swept()
		if lookup {
			if f.serving("ollama") || !strings.Contains(f.seen(), "signal-ollama") {
				t.Fatalf("S1 the second sweep did not stop the orphan %s", f.seen())
			}
		} else {
			if !f.serving("ollama") || strings.Contains(f.seen(), "signal-ollama") {
				t.Fatalf("S1 %s", f.seen())
			}
			f.set("stopped-ollama")
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("S1 the orphan did not end")
			}
		}
		f.free("ollama")
	})
	t.Run("blocked-for-good", func(t *testing.T) {
		f := newLifeFix(t)
		f.external("lmstudio")
		f.unfinished("lmstudio")
		f.swept()
		f.swept()
		if !f.serving("lmstudio") || f.ran() {
			t.Fatalf("H9 %s", f.seen())
		}
		f.free("lmstudio")
	})
	t.Run("health-cancelled-before-signal", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("ollama")
		f.state("ollama").plat.Runtime.Health = &Probe{HTTP: "http://127.0.0.1:{port}/", IntervalS: 1}
		if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err != nil {
			t.Fatalf("start: %s", plain(err))
		}
		f.set("slow-stop")
		done := make(chan struct{})
		go func() { f.e.shutdownOp(); close(done) }()
		awaitOp(t, "the signal", func() bool { return strings.Contains(f.seen(), "signal-ollama") })
		f.set("unready-ollama")
		reported := func() bool {
			return slices.ContainsFunc(f.e.reporter.snapshot(), func(e serviceError) bool { return e.ID == unhealthyID("ollama") })
		}
		// Longer than one probe interval: only a loop that still runs can report in it.
		for deadline := time.Now().Add(1500 * time.Millisecond); !reported() && time.Now().Before(deadline); {
			time.Sleep(2 * time.Millisecond)
		}
		early := reported()
		f.set("release-stop")
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("H10 did not return")
		}
		if early {
			t.Fatal("H11 the health loop reported an engine that was being stopped")
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.external("lmstudio")
		f.block("ollama", "unreadable")
		f.block("lmstudio", "unreadable")
		before := f.saved()
		f.swept()
		if f.serving("ollama") || !f.serving("lmstudio") || f.ran() && strings.Contains(f.seen(), "stopcmd-") || f.saved() != before {
			t.Fatalf("H12 %t %t %s", f.serving("ollama"), f.serving("lmstudio"), f.seen())
		}
	})
	t.Run("during-command-start", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("lmstudio")
		f.set("unready-lmstudio")
		before := f.saved()
		done := make(chan error, 1)
		go func() { done <- f.e.startOp(context.Background(), "lmstudio", startOpts{}) }()
		awaitOp(t, "the engine", func() bool { return f.serving("lmstudio") || len(done) == 1 })
		f.swept()
		if err := <-done; !errors.Is(err, context.Canceled) || f.serving("lmstudio") || f.saved() != before {
			t.Fatalf("H13 %t %s", f.serving("lmstudio"), plain(err))
		}
		f.free("lmstudio")
	})
	t.Run("adopted-clear", func(t *testing.T) {
		f := newLifeFix(t)
		f.external("lmstudio")
		f.swept()
		f.down("lmstudio", "H5")
		if !strings.Contains(f.seen(), "stopcmd-lmstudio") {
			t.Fatalf("H5 %s", f.seen())
		}
	})
	t.Run("second-caller", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.set("slow-stop")
		first, second := make(chan struct{}), make(chan bool, 1)
		go func() { f.e.shutdownOp(); close(first) }()
		awaitOp(t, "the signal", func() bool {
			select {
			case <-first:
				return true
			default:
				return strings.Contains(f.seen(), "signal-ollama")
			}
		})
		go func() { f.e.shutdownOp(); second <- f.flag("release-stop") }()
		// Only a chance to return too early; the answer above is the proof.
		select {
		case released := <-second:
			second <- released
		case <-time.After(200 * time.Millisecond):
		}
		f.set("release-stop")
		select {
		case released := <-second:
			if !released || f.serving("ollama") {
				t.Fatal("H6 the second caller returned before the sweep finished")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("H6 did not return")
		}
		<-first
	})
}

func TestLifecycleRestartCancelBeforeStop(t *testing.T) {
	f := newLifeFix(t)
	f.ready("ollama")
	if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err != nil {
		t.Fatalf("start: %s", plain(err))
	}
	t.Cleanup(func() {
		f.set("quit")
		awaitOp(t, "ollama down", func() bool { return !f.serving("ollama") })
	})
	st := f.state("ollama")
	st.lockOperation()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(st.unlockOperation) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	entered := make(chan struct{})
	f.hook = func(method, engine string) {
		if method == "prepare-start" && engine == "ollama" {
			close(entered)
		}
	}
	go func() {
		defer close(finished)
		done <- f.e.restartOp(ctx, "ollama")
	}()
	t.Cleanup(func() {
		cancel()
		unlock()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
		}
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("restartOp did not call prepare-start")
	}
	cancel()
	unlock()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("P1 restartOp: want context.Canceled, got %s", plain(err))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restartOp did not return")
	}
	if !f.serving("ollama") || strings.Contains(f.seen(), "signal-ollama") {
		t.Fatalf("P1 restartOp stopped a running engine after cancel: serving=%t seen=%s", f.serving("ollama"), f.seen())
	}
	f.free("ollama")
}
