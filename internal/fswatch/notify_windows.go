// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Kernel events on Windows, one recursive ReadDirectoryChangesW per root, which also covers SMB shares

//go:build windows

package fswatch

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SMB servers refuse change buffers above 64 KiB
const changeBufferSize = 64 * 1024

type directoryChanges struct {
	ctx      context.Context
	wg       *sync.WaitGroup
	deliver  func(change)
	overflow func(string)
	failed   func(string, error)
	mu       sync.Mutex
	roots    map[string]context.CancelFunc
}

func newNotifier(ctx context.Context, wg *sync.WaitGroup, deliver func(change), overflow func(string), failed func(string, error)) (notifier, error) {
	return &directoryChanges{ctx: ctx, wg: wg, deliver: deliver, overflow: overflow, failed: failed, roots: map[string]context.CancelFunc{}}, nil
}

// Handles below a folder block renaming it in Explorer and over SMB, so the root is the only folder held open
func (n *directoryChanges) recursive() bool { return true }

func (n *directoryChanges) add(root string) error {
	name, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	n.mu.Lock()
	if previous, ok := n.roots[root]; ok {
		previous()
	}
	n.roots[root] = cancel
	n.mu.Unlock()
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		defer windows.CloseHandle(handle)
		if err := n.read(ctx, root, handle); err != nil && ctx.Err() == nil {
			n.failed(root, err)
		}
	}()
	return nil
}

func (n *directoryChanges) remove(root string) {
	n.mu.Lock()
	cancel, ok := n.roots[root]
	delete(n.roots, root)
	n.mu.Unlock()
	if ok {
		cancel()
	}
}

func (n *directoryChanges) close() error {
	n.mu.Lock()
	for root, cancel := range n.roots {
		cancel()
		delete(n.roots, root)
	}
	n.mu.Unlock()
	return nil
}

func (n *directoryChanges) read(ctx context.Context, root string, handle windows.Handle) error {
	ready, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ready)
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(stop)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.SetEvent(stop)
		case <-done:
		}
	}()

	// DWORD alignment is required for the records, which a uint32 backing array guarantees
	words := make([]uint32, changeBufferSize/4)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), changeBufferSize)
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE
	for {
		if err := windows.ResetEvent(ready); err != nil {
			return err
		}
		overlapped := windows.Overlapped{HEvent: ready}
		if err := windows.ReadDirectoryChanges(handle, &buf[0], changeBufferSize, true, mask, nil, &overlapped, 0); err != nil {
			return err
		}
		which, err := windows.WaitForMultipleObjects([]windows.Handle{ready, stop}, false, windows.INFINITE)
		if err != nil {
			return err
		}
		if which == windows.WAIT_OBJECT_0+1 {
			_ = windows.CancelIoEx(handle, &overlapped)
			var ignored uint32
			_ = windows.GetOverlappedResult(handle, &overlapped, &ignored, true)
			return nil
		}
		var got uint32
		if err := windows.GetOverlappedResult(handle, &overlapped, &got, false); err != nil {
			return err
		}
		// An empty completion means the buffer overflowed and the changes in it are lost
		if got == 0 {
			n.overflow(root)
			continue
		}
		n.parse(root, buf[:got])
	}
}

func (n *directoryChanges) parse(root string, buf []byte) {
	offset := 0
	for offset < len(buf) {
		info := (*windows.FileNotifyInformation)(unsafe.Pointer(&buf[offset]))
		name := windows.UTF16ToString(unsafe.Slice(&info.FileName, info.FileNameLength/2))
		op := opWritten
		switch info.Action {
		case windows.FILE_ACTION_ADDED, windows.FILE_ACTION_RENAMED_NEW_NAME:
			op = opCreated
		case windows.FILE_ACTION_REMOVED:
			op = opRemoved
		case windows.FILE_ACTION_RENAMED_OLD_NAME:
			op = opRenamed
		}
		n.deliver(change{path: filepath.Join(root, name), op: op})
		if info.NextEntryOffset == 0 {
			return
		}
		offset += int(info.NextEntryOffset)
	}
}

func limitReason(err error) (string, bool) {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return ReasonWatchDenied, true
	}
	return ReasonNotifyFailed, false
}

// Explorer allocates a copy's full size first, so only an open writer tells that the copy is still running
func stillWriting(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
	}
	_ = windows.CloseHandle(handle)
	return false
}
