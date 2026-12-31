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

// Package ui implements shfm's interactive interface with bubbletea:
// single/dual pane, keyboard and mouse navigation (including drag&drop),
// multi-selection, background tasks with progress, and every file
// operation.
package ui

import (
	"fmt"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"shfm/internal/archive"
	"shfm/internal/config"
	"shfm/internal/fusemount"
	"shfm/internal/localsend"
	"shfm/internal/opener"
	"shfm/internal/origperm"
	"shfm/internal/semantic"
	"shfm/internal/vfs"
	"shfm/internal/wlclip"
)

type dragState struct {
	active    bool
	moved     bool
	pane      int
	names     []string
	fromDir   string
	startIdx  int
	startX    int
	startY    int
	startTime time.Time
	hoverPane int
	hoverIdx  int
}

type clickMemo struct {
	pane int
	idx  int
	t    time.Time
}

// Model is the application's complete state.
type Model struct {
	panes    [2]*Pane
	active   int
	dualPane bool

	width, height int

	clipboard Clipboard
	cfg       *config.Config
	keymap    *config.KeyMap

	dialog Dialog

	status    string
	statusErr bool

	drag      dragState
	lastClick clickMemo

	sourceMenuEntries []sourceMenuEntry

	// dialogRect is the rectangle (absolute terminal cells) occupied by the
	// current dialog box, computed on every render: used to route mouse
	// clicks to source-menu items or form fields.
	dialogRect rect

	// auth is the pending polkit password request, if any: see auth.go.
	auth *authState

	// archiveKind is the format last chosen for a new archive, offered
	// first next time (see archive.go).
	archiveKind archive.Kind

	// stagedImage is a disk image extracted to be written onto a drive
	// and still waiting for it (see writeimage.go), nil when none.
	stagedImage *diskImage

	// Background task tracking (copy/move/delete): see tasks.go.
	tasks         []*Task
	nextTaskID    int
	taskCh        chan taskMsg
	sizeCh        chan dirSizeMsg
	connectCh     chan connectResultMsg
	nextConnectID int
	mirrorCheckID int // last background mirror check started (see doMirrorPaste)

	// openCh tracks the background opening of remote entries (SMB/NFS/
	// SFTP/MTP) with an external app: see openremote.go.
	openCh     chan openResultMsg
	nextOpenID int

	// mounts exposes network sources to external apps through FUSE (see
	// internal/fusemount); nil (e.g. in tests) opens remote entries via a
	// temp copy instead. Set by SetMountManager.
	mounts *fusemount.Manager

	// queued are commands an action wants run, for actions that return
	// none themselves: Update runs them with its own (see queueCmd).
	queued []tea.Cmd

	// Background recursive search (see search.go): searchCh delivers
	// results, searchState (indexed by pane) tracks each pane's own
	// in-flight walk, if any, so a bare Esc (no dialog open) cancels the
	// active pane's search specifically — searching both panes at once
	// (start one, switch panes, start another) must not let the second
	// search's Esc/cancel or "latest request" bookkeeping clobber the
	// first, unrelated one.
	searchCh     chan searchResultMsg
	nextSearchID int
	searchState  [2]paneSearchState

	// Semantic (content) search — see internal/semantic and
	// semanticsearch.go. semanticEngine is the (possibly stub, see
	// semantic.Available) engine; semanticIndexing tracks which folder
	// paths currently have a background index build running, so Ctrl+F
	// doesn't start a duplicate one.
	semanticEngine   semantic.Engine
	semanticCh       chan semanticMsg
	semanticIndexing map[string]bool

	// Automatic mirrors (see mirror.go): per-pair runtime state, and the
	// non-local sources running mirrors still use (fsLeases), whose Close
	// is deferred (fsCloseLater) if a pane switches away meanwhile.
	mirrors      map[string]*mirrorRuntime
	fsLeases     map[vfs.FileSystem]int
	fsCloseLater map[vfs.FileSystem]bool

	// Shared system clipboard (see sysclip.go): nil when disabled or
	// unavailable. extClip holds the file URIs another application last
	// copied; useExtClip says they're newer than shfm's own clipboard.
	sysclip    *wlclip.Client
	sysclipCh  chan sysclipFilesMsg
	extClip    []string
	useExtClip bool
	// sysclipWaiting: a command already waits on sysclipCh.
	// sysclipAnnounce: the sharing was just turned on, so its outcome
	// goes in the status line.
	sysclipWaiting, sysclipAnnounce bool

	// picker is set when shfm runs as a file chooser: see picker.go.
	picker *pickerState

	// Encrypted vaults unlocked this session, by vaultKey (see vault.go);
	// lastInput is the last key press or click, for their auto-lock, whose
	// periodic check is running when vaultTicking.
	vaults       map[string]*vaultSession
	lastInput    time.Time
	vaultTicking bool

	// Permissions as they were before the Properties dialog first changed
	// them, to restore (see origperm.go); loaded on first use.
	origPerms *origperm.Store

	// LocalSend (see localsend.go): the Service, once started; its
	// messages; the requests waiting to be shown; the dialog shown over
	// the others.
	ls        *localsend.Service
	lsCh      chan tea.Msg
	lsQueue   []*localsend.Request
	lsOverlay *lsOverlay

	// The help line's carousel (see helpline.go): the hints it last showed,
	// how far they have scrolled, and whether its tick is running.
	helpText    string
	helpOffset  int
	helpTicking bool

	quitting bool
}

type rect struct{ x0, y0, w, h int }

// New creates the initial model, opening both panes where start says (see
// Start and resolveStart): the user's home folder (or / on error; see
// homeOrRoot) by default. keymap resolves keypresses to actions in
// handleKey — see internal/config's KeyMap and config.LoadKeyMap.
func New(cfg *config.Config, keymap *config.KeyMap, start Start) *Model {
	dir, names := resolveStart(start)
	opener.TerminalCommand = cfg.Terminal
	local0 := vfs.NewLocalFS("Local", dir)
	local1 := vfs.NewLocalFS("Local", dir)
	m := &Model{
		cfg:       cfg,
		keymap:    keymap,
		taskCh:    make(chan taskMsg, 256),
		sizeCh:    make(chan dirSizeMsg, 256),
		connectCh: make(chan connectResultMsg, 8),
		openCh:    make(chan openResultMsg, 8),
		searchCh:  make(chan searchResultMsg, 8),
		sysclipCh: make(chan sysclipFilesMsg, 8),

		semanticEngine:   semantic.New(),
		semanticCh:       make(chan semanticMsg, 8),
		semanticIndexing: map[string]bool{},

		vaults: map[string]*vaultSession{},
		lsCh:   make(chan tea.Msg, 16),
	}
	m.panes[0] = NewPane(local0, dir, cfg.ShowHidden, 0, m.sizeCh)
	m.panes[1] = NewPane(local1, dir, cfg.ShowHidden, 1, m.sizeCh)
	if start.Pick != nil {
		m.startPicker(*start.Pick)
	}
	m.reveal(names)
	if start.Properties && len(names) > 0 {
		m.openProperties()
	}
	return m
}

func homeOrRoot() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/"
}

func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitForTaskMsg(), m.waitForSizeMsg(), m.waitForConnectMsg(), m.waitForOpenMsg(), m.waitForSearchMsg(), m.waitForSemanticMsg(), mirrorTick(time.Second), m.waitForLocalSendMsg()}
	// Receiving is on: other devices can send from the start (not in a
	// file chooser, a second shfm the user closes soon).
	if localsend.Available && m.cfg.LocalSendReceive && m.picker == nil {
		if err := m.startLocalSend(); err != nil {
			m.setError("LocalSend: %v", err)
		}
	}
	if m.cfg.ShareClipboard {
		m.sysclipWaiting = true
		cmds = append(cmds, connectSysclip, m.waitForSysclipMsg())
	}
	return tea.Batch(cmds...)
}

func (m *Model) activePane() *Pane   { return m.panes[m.active] }
func (m *Model) inactivePane() *Pane { return m.panes[1-m.active] }

func (m *Model) setStatus(format string, args ...interface{}) {
	m.status = fmt.Sprintf(format, args...)
	m.statusErr = false
}

func (m *Model) setError(format string, args ...interface{}) {
	m.status = fmt.Sprintf(format, args...)
	m.statusErr = true
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	if tick := m.ensureHelpTick(); tick != nil {
		m.queueCmd(tick)
	}
	if len(m.queued) > 0 {
		cmd = tea.Batch(append(m.queued, cmd)...)
		m.queued = nil
	}
	m.keepLocalSendOnTop()
	m.keepAuthOnTop()
	if m.quitting && cmd == nil {
		// A path that decided to quit (e.g. a choice made in file chooser
		// mode with a double click) may only have set the flag.
		return m, tea.Quit
	}
	return m, cmd
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		// Entries revealed at startup (see reveal) were chosen before the
		// list's height was known: scroll them into view now.
		for _, idx := range m.shownPanes() {
			m.panes[idx].fixOffset(m.paneGeom(idx).listH)
		}
		return nil
	case tea.KeyPressMsg:
		m.lastInput = time.Now()
		_, cmd := m.handleKey(msg)
		return cmd
	case tea.MouseMsg:
		m.lastInput = time.Now()
		_, cmd := m.handleMouse(msg)
		return cmd
	case vaultUnlockMsg:
		return m.handleVaultUnlock(msg)
	case vaultCreatedMsg:
		return m.handleVaultCreated(msg)
	case vaultPasswordMsg:
		m.handleVaultPassword(msg)
		return nil
	case vaultShowKeyMsg:
		m.handleVaultShowKey(msg)
		return nil
	case vaultTickMsg:
		return m.handleVaultTick()
	case splitOpenedMsg:
		m.handleSplitOpened(msg)
		return nil
	case splitCreatedMsg:
		m.handleSplitCreated(msg)
		return nil
	case taskMsg:
		m.handleTaskMsg(msg)
		if m.quitting {
			// A file chooser's choice, once copied (see pickcopy.go).
			return tea.Quit
		}
		return m.waitForTaskMsg()
	case dirSizeMsg:
		m.handleDirSizeMsg(msg)
		return m.waitForSizeMsg()
	case connectResultMsg:
		m.handleConnectResult(msg)
		return m.waitForConnectMsg()
	case openResultMsg:
		m.handleOpenResult(msg)
		return m.waitForOpenMsg()
	case searchResultMsg:
		m.handleSearchResultMsg(msg)
		return m.waitForSearchMsg()
	case semanticMsg:
		m.handleSemanticMsg(msg)
		return m.waitForSemanticMsg()
	case mirrorTickMsg:
		return m.handleMirrorTick()
	case helpTickMsg:
		return m.handleHelpTick()
	case sysclipReadyMsg:
		m.handleSysclipReady(msg)
		return nil
	case sysclipFilesMsg:
		m.handleSysclipFiles(msg)
		return m.waitForSysclipMsg()
	case terminalHandoffMsg:
		return m.handleTerminalHandoff(msg)
	case mirrorCheckMsg:
		m.handleMirrorCheck(msg)
		return nil
	case propsStatMsg:
		m.handlePropsStat(msg)
		return nil
	case rootListMsg:
		m.handleRootList(msg)
		return nil

	case elevatedDoneMsg:
		m.handleElevatedDone(msg)
		return nil
	case editorReadyMsg:
		return m.handleEditorReady(msg)
	case editorDoneMsg:
		m.handleEditorDone(msg)
		return nil
	case lsChangedMsg, lsIncomingMsg, lsWithdrawnMsg, lsPINAskMsg:
		return m.handleLocalSendMsg(msg)
	case authPromptMsg:
		m.handleAuthPrompt(msg)
		return nil
	case authWithdrawnMsg:
		m.handleAuthWithdrawn(msg)
		return nil
	case tea.PasteMsg:
		// Text pasted in the terminal (bracketed paste): a single line,
		// without the line break copying often takes along.
		msg.Content = strings.TrimRight(msg.Content, "\r\n")
		return m.updateFocusedInput(msg)
	}
	// Anything else is for the text field being typed in, if any: the
	// clipboard's content its own paste key (Ctrl+V) fetches, for one.
	return m.updateFocusedInput(msg)
}

// updateFocusedInput hands msg to the text field with the focus — the
// open dialog's, or the PATH field being edited — keeping what depends on
// its text (a live filter) up to date.
func (m *Model) updateFocusedInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	if d := &m.dialog; d.Kind != DialogNone {
		if d.FocusIdx < 0 || d.FocusIdx >= len(d.Inputs) {
			return nil
		}
		selected := ""
		if d.Kind == DialogAssociations && d.ItemIdx >= 0 && d.ItemIdx < len(d.AssocShown) {
			selected = d.AssocShown[d.ItemIdx].MimeType
		}
		before := d.Inputs[d.FocusIdx].Value()
		d.Inputs[d.FocusIdx], cmd = d.Inputs[d.FocusIdx].Update(msg)
		if d.Inputs[d.FocusIdx].Value() == before {
			return cmd
		}
		switch d.Kind {
		case DialogSearch:
			if !d.SearchRecursive {
				m.applyLiveFilter()
			}
		case DialogAssociations:
			m.filterAssociations(selected)
		case DialogChooseApp:
			d.ItemIdx = -1
			m.filterAppChooser()
		}
		return cmd
	}
	if p := m.activePane(); p.PathEditing {
		p.PathInput, cmd = p.PathInput.Update(msg)
	}
	return cmd
}

// handleKey routes a keyboard event: to the active dialog's fields if one
// is open; to the PATH text input if the active pane is in path-editing
// mode (Ctrl+P or a click on the field); otherwise to normal
// navigation/shortcuts, resolved from the pressed key to a config.Action
// via m.keymap (see internal/config's KeyMap) — the actual key each action
// fires on is configurable (keybindings.conf), so this function only ever
// switches on the resolved Action, never on msg.String() directly.
//
// The default shortcut scheme never uses function keys F1-F12 (often
// absent or hard to reach on modern keyboards): every action goes through
// Ctrl combinations (and, for "alternative" variants, Ctrl+Alt) — a user
// customizing keybindings.conf is of course free to use them.
func (m *Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.dialog.Kind != DialogNone {
		cmd, _ := m.updateDialogKey(msg)
		return m, cmd
	}

	if p := m.activePane(); p.PathEditing {
		return m, m.handlePathEditKey(msg)
	}
	if cmd, ok := m.lockedDirKey(msg); ok {
		return m, cmd
	}

	action, ok := m.keymap.ActionFor(msg.String())
	if !ok {
		return m, nil
	}

	if m.pickKey(action) {
		return m, nil
	}

	listHeight := m.listHeight()
	p := m.activePane()

	switch action {
	case config.ActionQuit:
		m.requestQuit()
		if m.quitting {
			return m, tea.Quit
		}
		return m, nil

	// --- search / filter ---
	case config.ActionSearch:
		m.openSearch()
	case config.ActionSemanticSearch:
		m.openSemanticSearch()
	case config.ActionCancel:
		switch {
		case m.searchState[m.active].running:
			m.cancelSearch()
		case p.ShowingSearchResults:
			p.ExitSearchResults()
		case p.FilterActive:
			p.ClearFilter()
		case m.picker != nil:
			m.pickCancel()
			return m, tea.Quit
		}

	// --- help and layout ---
	case config.ActionHelp:
		m.openHelp()
	case config.ActionAbout:
		m.openAbout()
	case config.ActionToggleLayout:
		m.toggleLayout()
	case config.ActionToggleIcons:
		m.toggleIcons()
	case config.ActionShareClipboard:
		m.toggleShareClipboard()
	case config.ActionToggleHidden:
		m.toggleHidden(listHeight)
	case config.ActionTaskList:
		m.openTaskList()
	case config.ActionLockVaults:
		m.lockVaultsAction()
	case config.ActionLocalSend:
		m.openLocalSend()

	// --- cursor / pane navigation ---
	case config.ActionCursorUp:
		p.MoveCursor(-1, listHeight)
	case config.ActionCursorDown:
		p.MoveCursor(1, listHeight)
	case config.ActionPaneLeft:
		if m.dualPane {
			m.active = 0
		}
	case config.ActionPaneRight:
		if m.dualPane {
			m.active = 1
		}
	case config.ActionSwitchPane:
		m.active = 1 - m.active
	case config.ActionPageUp:
		p.MoveCursor(-listHeight, listHeight)
	case config.ActionPageDown:
		p.MoveCursor(listHeight, listHeight)
	case config.ActionGoTop:
		p.Cursor, p.Offset = 0, 0
	case config.ActionGoBottom:
		p.MoveCursor(p.Len(), listHeight)
	case config.ActionActivate:
		m.enterOrOpen()
	case config.ActionGoUp:
		if p.Mode == PaneNormal {
			p.GoUp()
		}

	// --- selection ---
	case config.ActionToggleSelect:
		if p.Mode == PaneNormal {
			p.ToggleSelectCurrent()
			p.MoveCursor(1, listHeight)
		}
	case config.ActionSelectAll:
		if p.Mode == PaneNormal {
			p.SelectAll()
		}
	case config.ActionDeselectAll:
		p.DeselectAll()

	// --- copy / paste / move / delete ---
	case config.ActionCopy:
		m.doCopyToClipboard()
	case config.ActionPaste:
		m.doPaste(true)
	case config.ActionPasteMove:
		m.doPaste(false)
	case config.ActionTrash:
		m.askDelete(true)
	case config.ActionDelete:
		m.askDelete(false)
	case config.ActionMirror:
		return m, m.doMirrorPaste()

	// --- rename / new file / new folder / properties ---
	case config.ActionRename:
		m.askRename()
	case config.ActionNewFolder:
		m.askNewFolder()
	case config.ActionNewFile:
		m.askNewFile()
	case config.ActionProperties:
		m.openProperties()
	case config.ActionExtract:
		m.doExtract()
	case config.ActionAssociations:
		m.openAssociations()
	case config.ActionCompress:
		m.askCreateArchive()
	case config.ActionWriteImage:
		m.askWriteImage()

	// --- source and path ---
	case config.ActionSourceMenu:
		m.openSourceMenu()
	case config.ActionEditPath:
		p.BeginPathEdit()

	// --- trash ---
	case config.ActionToggleTrashView:
		m.toggleTrashView()
	case config.ActionRestoreOrRefresh:
		if p.Mode == PaneTrash {
			m.restoreTrashCurrent()
		} else if p.showsRootList() {
			return m, m.listAsRoot()
		} else {
			p.Load()
			m.setStatus("Refreshed")
		}
	case config.ActionEmptyTrash:
		if p.Mode == PaneTrash {
			m.askEmptyTrash()
		}
	}
	return m, nil
}

// handlePathEditKey routes keys to the PATH field's text input while the
// active pane is in path-editing mode.
func (m *Model) handlePathEditKey(msg tea.KeyMsg) tea.Cmd {
	p := m.activePane()
	switch msg.String() {
	case "esc":
		p.CancelPathEdit()
		return nil
	case "enter":
		if err := p.CommitPathEdit(); err != nil {
			m.setError("Invalid path: %v", err)
		} else {
			m.setStatus("Path updated")
		}
		return nil
	}
	var cmd tea.Cmd
	p.PathInput, cmd = p.PathInput.Update(msg)
	return cmd
}

func (m *Model) toggleLayout() {
	m.dualPane = !m.dualPane
}

// toggleHidden shows or hides hidden entries (dotfiles, and lost+found at a
// filesystem's root) in both panes, remembering the choice in the config.
func (m *Model) toggleHidden(listHeight int) {
	m.cfg.ShowHidden = !m.cfg.ShowHidden
	m.cfg.Save()
	for _, p := range m.panes {
		if p != nil {
			p.SetShowHidden(m.cfg.ShowHidden, listHeight)
		}
	}
	if m.cfg.ShowHidden {
		m.setStatus("Showing hidden files")
	} else {
		m.setStatus("Hiding hidden files")
	}
}

// toggleIcons turns the Nerd Font icons off, or asks before turning them
// on: only once a Nerd Font is found installed, warning that the icons may
// upset the layout.
func (m *Model) toggleIcons() {
	if m.cfg.NerdIcons {
		m.setNerdIcons(false)
		return
	}
	font := findNerdFont()
	if font == "" {
		m.dialog = Dialog{Kind: DialogMessage, Title: "Nerd Font icons",
			Message: "No Nerd Font found on this system, so the icons stay off.\n\n" +
				"Install one from https://www.nerdfonts.com/ and make it the " +
				"terminal's font, then try again."}
		return
	}
	m.dialog = Dialog{Kind: DialogConfirmIcons, Title: "Nerd Font icons",
		Message: "Found the Nerd Font \"" + font + "\".\n\n" +
			"The icons show up only if the terminal uses a Nerd Font, and they " +
			"may cause some layout problems in the TUI: depending on the " +
			"terminal and the font, an icon can spill over into the next " +
			"cell and shift the columns.\n\nTurn them on?"}
}

// setNerdIcons turns the Nerd Font icons on or off, remembering the
// choice in the config.
func (m *Model) setNerdIcons(on bool) {
	m.cfg.NerdIcons = on
	m.cfg.Save()
	if on {
		m.setStatus("Nerd Font icons on")
	} else {
		m.setStatus("Nerd Font icons off")
	}
}

// queueCmd has Update run cmd once the current message is handled.
func (m *Model) queueCmd(cmd tea.Cmd) { m.queued = append(m.queued, cmd) }

// SetMountManager sets the manager of the FUSE mounts through which remote
// entries are opened with external apps (see Model.mounts). The caller
// owns it, and unmounts everything once the program exits.
func (m *Model) SetMountManager(mg *fusemount.Manager) { m.mounts = mg }

// requestQuit quits immediately if no background task is still running and
// no app is still using a file opened through a FUSE mount; otherwise opens
// a confirmation dialog warning about what quitting now would interrupt.
func (m *Model) requestQuit() {
	var warnings []string
	title := "Background tasks are running"
	if m.hasRunningTasks() {
		n := 0
		for _, t := range m.tasks {
			if !t.Finished {
				n++
			}
		}
		warnings = append(warnings, fmt.Sprintf(
			"%d background task(s) are still running.\nQuitting now will abandon them, possibly leaving\ncopies/moves/deletions incomplete.", n))
	}
	if m.mounts != nil && m.mounts.Busy() {
		if len(warnings) == 0 {
			title = "Remote files are still open"
		}
		warnings = append(warnings,
			"An application still has files open from a network\nsource: quitting shfm will cut its access to them.")
	}
	if len(warnings) > 0 {
		m.dialog = Dialog{Kind: DialogConfirmQuit, Title: title, Message: strings.Join(warnings, "\n\n")}
		return
	}
	m.quitting = true
}

func (m *Model) listHeight() int {
	g := m.paneGeom(m.active)
	if g.listH < 1 {
		return 1
	}
	return g.listH
}

func (m *Model) enterOrOpen() {
	p := m.activePane()
	if p.Mode == PaneTrash {
		m.restoreTrashCurrent()
		return
	}
	if m.enterVault() {
		return
	}
	if p.Activate() {
		return
	}
	if e, ok := p.CurrentEntry(); ok && !e.IsDir {
		if m.picker != nil {
			m.pickActivateFile(e)
			return
		}
		m.openWithDefaultApp(e)
	}
}
