//go:build !windows

package ui

import "linux-file-look/internal/app"

func virtualDragSupported() bool { return false }

func startNativeVirtualFileDrag(_ *app.DragStreamBatch, done func(error)) {
	if done != nil {
		done(nil)
	}
}
