// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"nvpair-shared/enginecoord"
)

var exitStatusPrefixRe = regexp.MustCompile(`^exit status \d+: `)

// formatEnginePullError renders a user-facing message for a model-pull failure
// attributable to the engine (CLI stderr, engine HTTP response, etc.).
func formatEnginePullError(displayName string, err error) string {
	detail := unwrapPullCause(err)
	if detail == "" {
		return fmt.Sprintf("%s experienced an error while downloading a model.", displayName)
	}
	return fmt.Sprintf("%s experienced an error while downloading a model: %s", displayName, detail)
}

// unwrapPullCause strips internal wrappers so the engine's own diagnostic text
// is shown to the user.
func unwrapPullCause(err error) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	const actionFailed = "action command failed: "
	if strings.HasPrefix(s, actionFailed) {
		s = strings.TrimPrefix(s, actionFailed)
	}
	s = exitStatusPrefixRe.ReplaceAllString(s, "")
	s = strings.TrimPrefix(s, "Error: ")
	return strings.TrimSpace(s)
}

const (
	engineBusyMessage        = "Another PAIR process is changing this engine. Try again when it finishes."
	engineUnsupportedMessage = "Engine changes require Apple silicon with local APFS and ownership enabled, or Linux with an EXT filesystem."
	unsafeIntentMessage      = "PAIR cannot trust the on/off choices file. Repair and Reset are blocked until you fix the file or its folder by hand."
	damagedIntentMessage     = "The file that remembers engine on/off choices is damaged. Use Reset to forget all four engines’ choices."
)

var (
	errUnsupportedEngineName = errors.New("PAIR manages only Ollama, LM Studio, oMLX and llama.cpp; engines with other names are not supported")
	errUnknownEngine         = errors.New("unknown engine")
)

type reservedAliasError int

func (port reservedAliasError) Error() string {
	return fmt.Sprintf("port %d is reserved by the inherited OLLAMA_HOST proxy alias", port)
}

// folderIssue is safe even when a filesystem error contains a user path.
func folderIssue(cause enginecoord.UnsafeCause) string {
	switch cause {
	case enginecoord.UnsafeSymlink:
		return "A PAIR data folder, an item in it, or a folder above it (including the home or configuration folder) is a symbolic link. Use real folders and files instead."
	case enginecoord.UnsafeDanglingLink:
		return "A symbolic link in the home or configuration folder has no target. Fix the link or use a real folder."
	case enginecoord.UnsafePermissions:
		return "A PAIR folder or file has unsafe permissions. Make it private to the current user."
	case enginecoord.UnsafeOwner:
		return "A PAIR folder or file belongs to another user. Use folders and files owned by the current user."
	case enginecoord.UnsafeUserDir:
		return "PAIR cannot safely change the permissions of a folder used for other user data. Use a separate, private PAIR folder."
	default:
		return "PAIR cannot safely use an engine file or folder. Check the folder and its files by hand."
	}
}

func folderFailureMessage(err error) string {
	if errors.Is(err, enginecoord.ErrUnsupported) {
		return engineUnsupportedMessage
	}
	cause := enginecoord.ClassifyUnsafe(err)
	if cause == enginecoord.UnsafeNone && errors.Is(err, fs.ErrPermission) {
		cause = enginecoord.UnsafePermissions
	}
	return folderIssue(cause)
}

// Never use a wrapped coordination error as user copy: the wrappers can
// describe store internals, paths, and diagnostics unsuitable for the UI.
func (e *Executor) coordinationMessage(engine string, err error) string {
	switch {
	case errors.Is(err, enginecoord.ErrBusy):
		return engineBusyMessage
	case errors.Is(err, enginecoord.ErrUnsafe):
		return folderFailureMessage(err)
	case errors.Is(err, enginecoord.ErrUnsupported):
		return engineUnsupportedMessage
	case errors.Is(err, enginecoord.ErrUnfinished), errors.Is(err, enginecoord.ErrUncertain):
		if reason, _ := recoveryBlock(engine, engineRecord(e.baseDir, engine)); reason != "" {
			return reason
		}
		if errors.Is(err, enginecoord.ErrUncertain) {
			return "PAIR could not verify the previous engine change. Open the engine’s settings and use Repair if offered."
		}
		return "A previous engine change did not finish. Check this engine’s recovery instructions before trying again."
	case errors.Is(err, errUnsupportedEngineName):
		return errUnsupportedEngineName.Error()
	case errors.Is(err, errUnknownEngine):
		return errUnknownEngine.Error()
	default:
		return ""
	}
}

// intentSaveError records what the operation did before reporting a failed
// write. Preserve the storage error for internal decisions and errors.Is.
type intentSaveError struct {
	cause   error
	enabled bool
	stopped bool
}

func (err *intentSaveError) Error() string {
	return fmt.Sprintf("persist engine desired state: %v", err.cause)
}
func (err *intentSaveError) Unwrap() error { return err.cause }

func (e *Executor) lifecycleMessage(engine string, err error) string {
	var saved *intentSaveError
	if errors.As(err, &saved) {
		status := e.inspectIntent()
		var outcome string
		switch {
		case saved.enabled:
			outcome = "The engine started, but its ON choice could not be saved."
		case saved.stopped:
			outcome = "The engine stopped, but its OFF choice could not be saved."
		default:
			outcome = "The OFF choice could not be saved. PAIR could not confirm that the engine stopped."
		}
		if status.State == "damaged" {
			e.reportDamagedIntent()
		}
		if status.Message != "" {
			return outcome + " " + status.Message
		}
		if reason := e.coordinationMessage(engine, err); reason != "" {
			return outcome + " " + reason
		}
		return outcome
	}
	var known *userError
	isKnown := errors.As(err, &known)
	if isKnown && known.partial {
		return known.msg
	}
	if msg := e.coordinationMessage(engine, err); msg != "" {
		return msg
	}
	if isKnown {
		return known.msg
	}
	var reserved reservedAliasError
	switch {
	case errors.As(err, &reserved):
		return reserved.Error()
	case errors.Is(err, errSettingsChanged):
		return errSettingsChanged.Error()
	case errors.Is(err, errCommandStillRunning):
		return "The engine is still serving or shutting down. Wait for it to stop, then try again."
	case errors.Is(err, context.Canceled):
		return "The engine operation was canceled."
	case errors.Is(err, context.DeadlineExceeded):
		return "The engine operation timed out. Check its status before trying again."
	case err.Error() == settingsRecoveryError:
		return settingsRecoveryError
	default:
		slog.Warn("engine operation failed", "category", failureCategory(err))
		return "PAIR could not complete the engine operation. Check the engine’s status before trying again."
	}
}

// managedMoveRefusal is a path-free reason on the existing internal move
// result, not an authorization or a claim that any effects took place.
func managedMoveRefusal(err error) string {
	switch {
	case errors.Is(err, enginecoord.ErrBusy):
		return "engine-changing"
	case errors.Is(err, enginecoord.ErrUnfinished), errors.Is(err, enginecoord.ErrUncertain):
		return "engine-recovery-pending"
	case errors.Is(err, enginecoord.ErrUnsupported):
		return "engine-storage-unsupported"
	case errors.Is(err, enginecoord.ErrUnsafe):
		switch enginecoord.ClassifyUnsafe(err) {
		case enginecoord.UnsafeSymlink, enginecoord.UnsafeDanglingLink:
			return "engine-folder-link"
		case enginecoord.UnsafePermissions, enginecoord.UnsafeOwner:
			return "engine-folder-access"
		default:
			return "engine-folder-unsafe"
		}
	default:
		return "the engine port could not be changed safely"
	}
}

// userError carries the path-free text shown to people. Error keeps the
// internal text for logs and tests.
type userError struct {
	msg     string
	cause   error
	partial bool // msg also reports what was done, so it outranks the cause
}

func (err *userError) Error() string { return err.cause.Error() }

func (err *userError) Unwrap() error { return err.cause }

// userFail attaches user text to cause. Cancellation keeps its own message.
func userFail(cause error, format string, args ...any) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return &userError{msg: fmt.Sprintf(format, args...), cause: cause}
}

// failureCategory names a failure for logs without its paths or text.
func failureCategory(err error) string {
	var path *os.PathError
	var link *os.LinkError
	var network net.Error
	var command *exec.ExitError
	switch {
	case errors.As(err, &path), errors.As(err, &link):
		return "filesystem"
	case errors.As(err, &network):
		return "network"
	case errors.As(err, &command):
		return "command"
	}
	return "other"
}
