// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/enginecoord"
)

// bundledManifests are the default engine manifests compiled into the
// binary, so the service always ships with them regardless of the
// install path. User/third-party manifests are discovered at runtime
// from the per-user config dir and override these by engine name.
//
//go:embed manifests/*.json
var bundledManifests embed.FS

func main() {
	if handleDownloadProcess() {
		return
	}
	if oneShotRequested(os.Args[1:]) {
		os.Exit(runOneShot(os.Args[1:]))
	}
	// Register these here too so ordinary --help advertises the one-shot modes.
	flag.Bool("list-engines", false, "print engine availability as JSON and exit (only --log-level may accompany this flag)")
	flag.String("resolve", "", "resolve an engine executable and runtime environment as JSON and exit (only --log-level may accompany this flag)")
	ipcPath := flag.String("ipc", "", "IPC endpoint: Unix domain socket path or Windows named pipe (default: stdin/stdout)")
	httpPort := flag.Int("http-port", 0, "if >0, serve the LAN HTTP surface (/v1/models) on this port so peers can enrich this node's model list; 0 disables it")
	controlPort := flag.Int("control-port", 0, "if >0 and this node is clustered, serve the cluster-scoped mTLS remote-control surface (ec: /v1/engines + remote install/pull/start/stop) on this port")
	reservedPort := flag.Int("reserved-port", 0, "local engine port reserved by the parent proxy; 0 disables the reservation")
	clusterDir := flag.String("cluster-dir", "", "cluster identity/pin directory; when set and this node holds a cluster identity, the ec remote-control surface (--control-port) turns on with pin-based mTLS")
	loadedPollSec := flag.Int("loaded-poll-interval", defaultLoadedPollSeconds, "seconds between loaded-model polls that drive engine:models-changed pushes; 0 disables the watcher")
	showVersion := flag.Bool("version", false, "print version and exit")
	resolveLevel := applog.RegisterFlag(nil, slog.LevelInfo)
	flag.Parse()

	if *showVersion {
		fmt.Println(Version)
		os.Exit(0)
	}

	applog.Init("nvpair-engine-manager", resolveLevel())

	var transport io.ReadWriteCloser
	if *ipcPath != "" {
		conn, err := dialIPC(*ipcPath)
		if err != nil {
			log.Fatalf("failed to connect to IPC endpoint %q: %v", *ipcPath, err)
		}
		transport = conn
		log.Printf("using IPC transport: %s", *ipcPath)
	} else {
		transport = newStdioTransport()
		log.Print("using stdio transport")
	}
	defer transport.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigCh:
			log.Printf("received %s, shutting down", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	codec := NewCodec(transport)
	defer codec.Close() // flush accepted frames before closing the transport
	manifestDir, installBase := userPaths()
	reg := buildRegistry(manifestDir)
	log.Printf("loaded %d engine manifest(s): %v", len(reg.Names()), reg.Names())

	reporter := NewReporter(codec)
	emit := func(method string, params any) { _ = codec.Notify(method, params) }
	if err := makeFoldersPrivate(installBase); err != nil {
		reporter.report(serviceError{
			ID: folderPrivateFailedID, Severity: "warning", Action: "none",
			Message: "PAIR could not make its engine folders private. " + folderFailureMessage(err),
		})
	}
	exec := NewExecutor(reg, reporter, emit, installBase)
	if err := exec.SetReservedPort(*reservedPort); err != nil {
		log.Fatalf("invalid --reserved-port: %v", err)
	}
	// engine:set-port persists the chosen port as a manifest override in the
	// same per-user engines/ dir that buildRegistry overlays.
	exec.overrideDir = manifestDir
	// Loaded-model watcher cadence. Integer seconds keeps parity with the other
	// flags, so the smallest positive interval is 1s; <=0 disables the watcher.
	if *loadedPollSec <= 0 {
		exec.loadedPollInterval = 0
	} else {
		exec.loadedPollInterval = time.Duration(*loadedPollSec) * time.Second
	}

	// Open a live view of the cluster identity. It powers both directions of
	// remote engine management: serving the ec surface (below) and dialing peers'
	// ec surfaces over pin-based mTLS (the engine:remote-* methods). Keypair
	// presence alone is not membership, so both directions gate on live
	// membership — a left/removed node with a leftover keypair serves and dials
	// nothing, and a node that joins while this process runs starts serving and
	// dialing without a restart.
	mesh := clustertrust.Open(*clusterDir)
	go mesh.Watch(ctx, nil)
	trustHub := startTrustChangeHub(ctx, *clusterDir)
	mgr := NewManager(codec, exec, mesh)
	mgr.trustChanges = trustHub

	// Optional LAN model-list surface (the em service, for peer discovery
	// enrichment). Off unless the parent opts in with --http-port. A node's model
	// inventory is cluster data, so the LAN side admits only pinned cluster peers;
	// the loopback side stays plain for this node's own scanner, which is what
	// keeps a standalone machine's own model list working. Non-fatal if the port
	// can't bind.
	if *httpPort > 0 {
		go serveHTTP(ctx, *httpPort, exec, mesh)
	}

	// Cluster-scoped mTLS remote-control surface (the ec service). It binds when
	// the parent opts in with --control-port, and admits a caller only while this
	// node is a live cluster member: the TLS identity is resolved per handshake,
	// so an unclustered node presents no leaf and every handshake is refused.
	// Binding on membership instead would leave this surface dark for the life of
	// the process on a node that joins a cluster after engine-manager started —
	// exactly the window in which the broker mints the identity.
	if *controlPort > 0 {
		go serveControl(ctx, *controlPort, exec, mesh, trustHub)
	}

	if err := mgr.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatalf("manager error: %v", err)
	}
	log.Print("shutdown complete")
}

// oneShotRequested selects the restricted parser before any service startup.
// Inspect all arguments so mixing service flags and one-shot flags fails closed,
// regardless of their order, rather than connecting to a parent's IPC endpoint.
func oneShotRequested(args []string) bool {
	for _, arg := range args {
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if strings.HasPrefix(arg, "-") && (name == "list-engines" || name == "resolve") {
			return true
		}
	}
	return false
}

func runOneShot(args []string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, strings.NewReplacer("\n", " ", "\r", " ").Replace(err.Error()))
		return 2
	}
	flags := flag.NewFlagSet("nvpair-engine-manager", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // errors below are exactly one line, without usage
	list := flags.Bool("list-engines", false, "list engines")
	engine := flags.String("resolve", "", "engine to resolve")
	logLevel := flags.String("log-level", "", "log level: debug|info|warn|error")
	if err := flags.Parse(args); err != nil {
		return fail(fmt.Errorf("invalid command-line flags"))
	}
	listSet, resolveSet, logLevelSet := false, false, false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "list-engines":
			listSet = true
		case "resolve":
			resolveSet = true
		case "log-level":
			logLevelSet = true
		}
	})
	if flags.NArg() != 0 || listSet == resolveSet || (listSet && !*list) || (resolveSet && *engine == "") {
		return fail(fmt.Errorf("use exactly one of --list-engines or --resolve <engine>, with only --log-level allowed"))
	}
	level := applog.LevelFromEnv(slog.LevelInfo)
	if logLevelSet {
		var err error
		level, err = applog.ParseLevel(*logLevel)
		if err != nil || strings.TrimSpace(*logLevel) == "" {
			return fail(fmt.Errorf("invalid --log-level: want debug|info|warn|error"))
		}
	}
	// Keep stdout machine-readable and stderr reserved for the single failure
	// reason. Only a valid, explicit debug value authorizes loader diagnostics;
	// an empty/invalid flag must never inherit debug from NVPAIR_LOG_LEVEL.
	if !logLevelSet || level != slog.LevelDebug {
		applog.SetOutput(io.Discard)
	}
	applog.Init("nvpair-engine-manager", level)
	manifestDir, _ := userPaths()
	reg := buildRegistry(manifestDir)
	var result any
	if *list {
		result = listEngines(reg, runtime.GOOS, runtime.GOARCH)
	} else {
		resolution, err := resolveEngine(reg, *engine, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return fail(err)
		}
		result = resolution
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fail(err)
	}
	return 0
}

// userPaths returns the per-user manifest-override directory and the
// base directory for user-scoped engine installs.
func userPaths() (manifestDir, installBase string) {
	root, err := appdir.Dir()
	if err != nil {
		return "", ""
	}
	return filepath.Join(root, "engines"), filepath.Join(root, "engine-bin")
}

// makeFoldersPrivate closes PAIR's own data and engine folders to other users
// before anything locks in them: the engine locks and stores refuse an open
// folder, which earlier releases created. Only a folder the current user owns
// is changed.
func makeFoldersPrivate(installBase string) error {
	if installBase == "" {
		return enginecoord.ErrUnsafe
	}
	var failures []error
	for _, dir := range []string{filepath.Dir(installBase), installBase} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			// Prefer the no-follow classification over MkdirAll's path error.
			if unsafe := enginecoord.MakePrivate(dir); unsafe != nil {
				err = unsafe
			}
			failures = append(failures, err)
			continue
		}
		failures = append(failures, enginecoord.MakePrivate(dir))
	}
	return errors.Join(failures...)
}

// buildRegistry loads the embedded manifests then overlays user
// manifests. A bad bundled manifest is a build defect (fatal); a bad
// user manifest is logged and skipped so it can't brick startup.
func buildRegistry(userManifestDir string) *Registry {
	reg := NewRegistry()
	if err := reg.LoadFS(bundledManifests, "manifests"); err != nil {
		log.Fatalf("bundled manifests invalid: %v", err)
	}
	if userManifestDir != "" {
		// Deep-merge per-user overrides onto the bundled manifests (rather
		// than wholesale replace) so a persisted port override pins only
		// runtime.port and keeps inheriting the rest. See registry.go.
		if err := reg.LoadOverrideDir(userManifestDir); err != nil {
			slog.Warn("skipping user manifests after load error", "dir", userManifestDir, "err", err)
		}
	}
	return reg
}
