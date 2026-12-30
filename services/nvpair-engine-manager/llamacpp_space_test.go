// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestLlamaDownloadFreeSpaceDropsDuringStreaming(t *testing.T) {
	for _, interval := range []string{"bytes", "time"} {
		t.Run(interval, func(t *testing.T) {
			size := int64(257 << 20)
			if interval == "time" {
				size = 24
			}
			change := func(repo *llamaHubRepo) {
				repo.Siblings[0].Size = size
				repo.Siblings[0].LFS.Size = size
			}
			ex, cache := llamaDownloadExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				chunk := make([]byte, 128<<10)
				for i := 0; i < (256<<20)/len(chunk); i++ {
					if _, err := w.Write(chunk); err != nil {
						return
					}
				}
				w.(http.Flusher).Flush()
				// Never send EOF: refusal must occur during streaming, not only at commit.
				<-r.Context().Done()
			}, change)
			run := func(t *testing.T) {
				checks := 0
				ex.llamaFreeSpace = func(f *os.File) (uint64, error) {
					checks++
					if checks == 1 {
						return 1 << 40, nil
					}
					info, err := f.Stat()
					if err != nil || !info.Mode().IsRegular() {
						t.Errorf("space recheck did not use transfer fd: %v", err)
					}
					return 0, nil
				}
				events, unsub := ex.progress.subscribe("llamacpp")
				defer unsub()
				observed := make(chan bool, 1)
				go func() {
					failed := false
					for ev := range events {
						if ev.Stage == "error" && strings.Contains(ev.Message, "not enough disk space") {
							failed = true
						}
					}
					observed <- failed
				}()
				done := make(chan error, 1)
				go func() { done <- pullLlamaTest(ex, "space-drop") }()
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), "not enough disk space") {
						t.Fatalf("disk-space refusal missing: %v", err)
					}
				case <-time.After(12 * time.Second):
					ex.CancelModelPull("llamacpp", llamaTestID, "space-drop")
					<-done
					t.Fatal("free space never rechecked during streaming")
				}
				if checks < 2 {
					t.Fatal("no streaming statfs")
				}
				files, err := os.ReadDir(cache)
				if err != nil || len(files) != 0 {
					t.Fatalf("own temporary file remains: %v %v", files, err)
				}
				unsub()
				if !<-observed {
					t.Fatal("disk-space error absent from progress/state")
				}
			}
			if interval == "bytes" {
				run(t)
				return
			}
			// The five seconds between space checks pass on fake time, so the
			// server is replaced by an in-process one.
			ex.llamaHub.client.Transport = slowLlamaHub(t, change)
			synctest.Test(t, run)
		})
	}
}

// slowLlamaHub answers the model listing, then streams 8 bytes, 8 more after
// 5.1 s, and never the end of the body.
func slowLlamaHub(t *testing.T, change func(*llamaHubRepo)) http.RoundTripper {
	repo := fixtureLlamaRepo(t)
	sum := sha256.Sum256(llamaTestBytes())
	repo.Siblings[0].LFS.SHA256 = hex.EncodeToString(sum[:])
	change(&repo)
	listing, err := json.Marshal(repo)
	if err != nil {
		t.Fatal(err)
	}
	return llamaCauseTransport(func(r *http.Request) (*http.Response, error) {
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, ContentLength: -1}
		if strings.HasPrefix(r.URL.Path, "/api/models/") {
			response.Body = io.NopCloser(bytes.NewReader(listing))
			return response, nil
		}
		body, writer := io.Pipe()
		closed := make(chan struct{})
		var once sync.Once
		response.Body = slowLlamaBody{body, func() { once.Do(func() { close(closed) }) }}
		go func() {
			defer writer.CloseWithError(context.Canceled)
			_, _ = writer.Write(llamaTestBytes()[:8])
			select {
			case <-time.After(5100 * time.Millisecond):
			case <-r.Context().Done():
				return
			case <-closed:
				return
			}
			_, _ = writer.Write(llamaTestBytes()[8:16])
			select {
			case <-r.Context().Done():
			case <-closed:
			}
		}()
		return response, nil
	})
}

type slowLlamaBody struct {
	*io.PipeReader
	closed func()
}

func (b slowLlamaBody) Close() error {
	b.closed()
	return b.PipeReader.Close()
}
