// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginesettings

import "time"

// Settings calls wait for stop, rebind, and readiness. The bundled Ollama
// probe permits ten minutes; configure adds time for stop and rebind, and
// each caller leaves headroom for the layer it waits on. Desktop's outer
// envelope is fourteen minutes (modular-runtime.ts).
const (
	ConfigureBudget = 10*time.Minute + 30*time.Second
	OperationBudget = ConfigureBudget + 30*time.Second
	// ArbitratedOperationBudget adds room for compensation, stops, and the
	// detached settle callback inside the unchanged ApplyBudget.
	ArbitratedOperationBudget = ConfigureBudget + time.Minute // 11 minutes 30 seconds
	// ApplyBudget is the broker end-to-end deadline, starting before admission.
	// It includes validation, execution/rollback, callback joins and convergence.
	ApplyBudget = OperationBudget + time.Minute // 12 minutes
	CallBudget  = ApplyBudget
	// Leave one minute outside the broker ApplyBudget for relay transport.
	RelayBudget = ApplyBudget + time.Minute // 13 minutes
)
