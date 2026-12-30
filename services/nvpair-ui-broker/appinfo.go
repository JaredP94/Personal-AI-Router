// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"

	"nvpair-shared/noderec"
)

func (b *Broker) handleSetAppInfo(msg *Message) {
	var params noderec.AppInfo
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid app info")
		return
	}
	app := noderec.ValidAppInfo(&params)
	if app == nil {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid app info")
		return
	}

	b.appInfoMu.Lock()
	changed := b.appInfo == nil || *b.appInfo != *app
	if changed {
		b.appInfo = app
	}
	b.appInfoMu.Unlock()

	if changed {
		b.pushPeerMetadataToNodeInfo()
		b.updateRuns.signal()
	}
	_ = b.codec.Respond(msg.ID, map[string]bool{"ok": true})
}
