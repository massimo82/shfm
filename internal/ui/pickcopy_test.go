// Copyright (C) 2026 Massimo Cavalleri <massimo.cavalleri@gmail.com>
//
// This file is part of shfm.
//
// shfm is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// shfm is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with shfm.  If not, see <https://www.gnu.org/licenses/>.

package ui

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"shfm/internal/pick"
	"shfm/internal/vfs"
)

// pickRemoteFS is a local tree posing as a network source: no local paths.
type pickRemoteFS struct {
	vfs.FileSystem
	open func(p string) (io.ReadCloser, error)
}

func (pickRemoteFS) Kind() vfs.Kind { return vfs.KindSMB }

func (f pickRemoteFS) Open(p string) (io.ReadCloser, error) {
	if f.open != nil {
		return f.open(p)
	}
	return f.FileSystem.Open(p)
}

// remotePicker is a picker on root, seen as a remote source, with the
// copies going to the returned folder.
func remotePicker(t *testing.T, req pick.Request, open func(string) (io.ReadCloser, error)) (m *Model, root, tmp string) {
	t.Helper()
	root = pickerTree(t)
	os.WriteFile(filepath.Join(root, "a.pdf"), []byte("pdf content"), 0o644)
	tmp = t.TempDir()
	old := pickCopyBases
	pickCopyBases = func() []string { return []string{tmp} }
	t.Cleanup(func() { pickCopyBases = old })
	req.CurrentFolder, req.CurrentFilter = root, -1
	m = newPickerModel(t, req)
	p := m.activePane()
	p.FS = pickRemoteFS{p.FS, open}
	p.Load()
	return m, root, tmp
}

// drainTasks applies task messages until no task is running.
func drainTasks(t *testing.T, m *Model) (last tea.Cmd) {
	t.Helper()
	for m.hasRunningTasks() {
		select {
		case msg := <-m.taskCh:
			_, last = m.Update(msg)
		case <-time.After(10 * time.Second):
			t.Fatal("the copy doesn't finish")
		}
	}
	return last
}

func wantEmpty(t *testing.T, dir string) {
	t.Helper()
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestPickRemoteFile(t *testing.T) {
	m, root, tmp := remotePicker(t, pick.Request{Mode: pick.ModeOpen}, nil)
	cursorOn(t, m.activePane(), "a.pdf")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.quitting || m.dialog.Kind != DialogProgress {
		t.Fatalf("dialog %v, want the copy's progress", m.dialog.Kind)
	}
	if !isQuitCmd(drainTasks(t, m)) {
		t.Fatal("shfm should quit once the file is copied")
	}
	m.DropPickCopy() // must keep a copy handed over
	r, ok := m.PickReply()
	if !ok || len(r.Paths) != 1 || filepath.Base(r.Paths[0]) != "a.pdf" || filepath.Dir(filepath.Dir(r.Paths[0])) != tmp {
		t.Fatalf("chosen %q, %v", r.Paths, ok)
	}
	if got, err := os.ReadFile(r.Paths[0]); err != nil || string(got) != "pdf content" {
		t.Fatalf("copy holds %q, %v", got, err)
	}
	info, _ := os.Stat(r.Paths[0])
	orig, _ := os.Stat(filepath.Join(root, "a.pdf"))
	if info.Mode().Perm() != 0o400 || !info.ModTime().Equal(orig.ModTime()) {
		t.Fatalf("copy has mode %v, time %v; want read-only, %v", info.Mode(), info.ModTime(), orig.ModTime())
	}
}

// TestPickRemoteSameName: search results may share their name.
func TestPickRemoteSameName(t *testing.T) {
	m, root, _ := remotePicker(t, pick.Request{Mode: pick.ModeOpen, Multiple: true}, nil)
	os.WriteFile(filepath.Join(root, "sub/a.pdf"), []byte("other"), 0o644)
	p := m.activePane()
	p.ShowSearchResults([]vfs.Entry{{Name: "a.pdf"}, {Name: "sub/a.pdf"}})
	p.Selected["a.pdf"], p.Selected["sub/a.pdf"] = true, true
	m.pickAccept()
	drainTasks(t, m)
	r, _ := m.PickReply()
	if len(r.Paths) != 2 {
		t.Fatalf("chosen %q; status %q", r.Paths, m.status)
	}
	for i, want := range []string{"pdf content", "other"} {
		if got, _ := os.ReadFile(r.Paths[i]); string(got) != want {
			t.Fatalf("%s holds %q, want %q", r.Paths[i], got, want)
		}
	}
}

func TestPickRemoteError(t *testing.T) {
	m, _, tmp := remotePicker(t, pick.Request{Mode: pick.ModeOpen},
		func(string) (io.ReadCloser, error) { return nil, errors.New("server gone") })
	cursorOn(t, m.activePane(), "a.pdf")
	m.enterOrOpen()
	drainTasks(t, m)
	if m.quitting || !m.statusErr || m.dialog.Kind != DialogNone {
		t.Fatalf("a failed copy should go back to the list with an error; status %q", m.status)
	}
	wantEmpty(t, tmp)
}

type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) { return len(p), nil }
func (endlessReader) Close() error               { return nil }

func TestPickRemoteCancel(t *testing.T) {
	m, _, tmp := remotePicker(t, pick.Request{Mode: pick.ModeOpen},
		func(string) (io.ReadCloser, error) { return endlessReader{}, nil })
	cursorOn(t, m.activePane(), "a.pdf")
	m.enterOrOpen()
	m.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	drainTasks(t, m)
	if _, ok := m.PickReply(); ok || m.quitting {
		t.Fatal("a cancelled copy should go back to the list")
	}
	wantEmpty(t, tmp)
}

// TestPickRemoteFolderRefused: an application would write to a copy.
func TestPickRemoteFolderRefused(t *testing.T) {
	for _, req := range []pick.Request{{Mode: pick.ModeOpen, Directory: true}, {Mode: pick.ModeSave}, {Mode: pick.ModeSaveFiles}} {
		m, _, tmp := remotePicker(t, req, nil)
		m.pickAccept()
		if m.quitting || !m.statusErr {
			t.Fatalf("%+v: a remote folder should be refused", req)
		}
		wantEmpty(t, tmp)
	}
}

func TestCleanPickCopies(t *testing.T) {
	_, _, tmp := remotePicker(t, pick.Request{Mode: pick.ModeOpen}, nil)
	past := time.Now().Add(-2 * pickCopyMaxAge)
	for _, name := range []string{pickCopyPrefix + "old", pickCopyPrefix + "new", "unrelated"} {
		dir := filepath.Join(tmp, name)
		os.Mkdir(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "f"), nil, 0o400)
		if name != pickCopyPrefix+"new" {
			os.Chtimes(dir, past, past)
		}
	}
	CleanPickCopies()
	left, _ := os.ReadDir(tmp)
	if len(left) != 2 || left[0].Name() != pickCopyPrefix+"new" {
		t.Fatalf("left: %v, want only the old copy removed", left)
	}
}
