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
	"os"
	"path/filepath"
	"syscall"
	"time"

	"shfm/internal/drives"
	"shfm/internal/fileops"
	"shfm/internal/pick"
	"shfm/internal/vfs"
)

// Files chosen on a remote source, in file chooser mode, are handed to the
// application as temporary local copies. Desktops with a daemon of their
// own (gvfs, kio-fuse) give it a path on a FUSE mount instead, but shfm's
// mounts end with it, and nothing tells when the application is done: a
// mail client may read an attachment only when the message is sent.
//
// For the same reason the copies outlive shfm: the next shfm to start
// removes those older than pickCopyMaxAge. They're read-only, so that an
// application editing one says it can't save, rather than save changes
// that would never reach the source.

const (
	pickCopyPrefix = "shfm-picked-"
	pickCopyMaxAge = 24 * time.Hour
)

// pickCopyBases are where the copies can go, in order of preference;
// replaced in tests. /tmp is often in memory: large files go to /var/tmp.
var pickCopyBases = func() []string {
	bases := []string{os.TempDir()}
	if bases[0] != "/var/tmp" {
		bases = append(bases, "/var/tmp")
	}
	return bases
}

var errPickCopySpace = errors.New("not enough temporary space")

// newPickCopyDir makes a private folder for size bytes of copies: in the
// first place they'd take less than half of the free space of, or else in
// the first they fit in.
func newPickCopyDir(size uint64) (string, error) {
	err := errPickCopySpace
	for _, share := range []uint64{2, 1} {
		for _, base := range pickCopyBases() {
			if total, free := drives.DiskUsage(base); total > 0 && size > free/share {
				continue
			}
			dir, derr := os.MkdirTemp(base, pickCopyPrefix)
			if derr == nil {
				return dir, nil
			}
			err = derr
		}
	}
	return "", err
}

// CleanPickCopies removes the copies made for applications (by any shfm of
// this user) more than pickCopyMaxAge ago.
func CleanPickCopies() {
	for _, base := range pickCopyBases() {
		dirs, _ := filepath.Glob(filepath.Join(base, pickCopyPrefix+"*"))
		for _, dir := range dirs {
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || time.Since(info.ModTime()) < pickCopyMaxAge {
				continue
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Getuid() {
				os.RemoveAll(dir)
			}
		}
	}
}

// DropPickCopy removes the copy in progress if shfm ends without a choice.
func (m *Model) DropPickCopy() {
	if m.picker != nil && m.picker.reply == nil && m.picker.copyDir != "" {
		os.RemoveAll(m.picker.copyDir)
	}
}

// pickNeedsCopy reports whether files chosen in p must be copied for the
// application to open them.
func (m *Model) pickNeedsCopy(p *Pane) bool {
	req := m.picker.req
	if req.Mode != pick.ModeOpen || req.Directory || p.Mode != PaneNormal || p.FS.Kind() == vfs.KindVault {
		return false
	}
	if lp, ok := p.FS.(vfs.LocalPath); ok {
		if _, ok := lp.LocalPath(p.Path); ok {
			return false
		}
	}
	return true
}

// pickAcceptRemote is the pick-accept key on files that need copying.
func (m *Model) pickAcceptRemote(p *Pane) {
	var files []vfs.Entry
	for _, name := range p.SelectedNames() {
		if e, ok := entryByName(p, name); ok && !e.IsDir {
			files = append(files, e)
		}
	}
	switch {
	case len(files) == 0:
		m.setError("Choose a file: Enter or double click on it")
	case len(files) > 1 && !m.picker.req.Multiple:
		m.setError("Only one file can be chosen")
	default:
		m.pickCopy(p, files)
	}
}

// pickCopy copies files of p's folder in the background, and then ends
// shfm with the copies as the choice.
func (m *Model) pickCopy(p *Pane, files []vfs.Entry) {
	ps := m.picker
	if ps.copying {
		m.setError("Already copying the chosen files")
		return
	}
	var size uint64
	for _, e := range files {
		if !e.SizeUnknown && e.Size > 0 {
			size += uint64(e.Size)
		}
	}
	dir, err := newPickCopyDir(size)
	if err != nil {
		m.setError("Could not copy: %v", err)
		return
	}
	src := p.FS
	items := make([]fileops.Item, len(files))
	dests := make([]string, len(files))
	for i, e := range files {
		items[i] = fileops.Item{FS: src, Path: src.Join(p.Path, e.Name)}
		// A search result's name includes its folders, kept here: two
		// results may have the same name. Rooted, it can't leave dir.
		dests[i] = filepath.Join(dir, filepath.Join("/", e.Name))
	}
	ps.copying, ps.copyDir = true, dir

	t := m.startTask(TaskPickCopy, len(items), func(prog *fileops.Progress) *fileops.Result {
		for _, d := range dests {
			if err := os.MkdirAll(filepath.Dir(d), 0o700); err != nil {
				prog.OnItem(0, len(items), filepath.Base(d), err)
				return &fileops.Result{Errors: []error{err}}
			}
		}
		res := fileops.CopyAs(items, vfs.NewLocalFS("local", "/"), dests, prog)
		if len(res.Errors) > 0 || res.Cancelled {
			os.RemoveAll(dir)
			return res
		}
		for i, d := range dests {
			if mt := files[i].ModTime; !mt.IsZero() {
				os.Chtimes(d, mt, mt)
			}
			os.Chmod(d, 0o400)
		}
		return res
	})
	t.notifyErrorsOnly = true
	t.onFinish = func(t *Task) {
		ps.copying = false
		if t.Cancelled || t.ErrorCount > 0 {
			ps.copyDir = ""
			m.dialog = Dialog{}
			if t.Cancelled {
				m.setStatus("Copy cancelled")
			} else {
				// The bare reason: the message is cut to one line.
				err := t.LastError
				if inner := errors.Unwrap(err); inner != nil {
					err = inner
				}
				m.setError("Copy failed: %v", err)
			}
			return
		}
		m.pickFinish(dests)
	}
	m.dialog = Dialog{Kind: DialogProgress, Title: t.Kind.String(), TaskID: t.ID}
}
