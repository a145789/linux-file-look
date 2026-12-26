package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/buildinfo"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/stream"
	"linux-file-look/internal/thumbhelper"
)

// Phase is the connection lifecycle shown in the window.
type Phase int

const (
	PhaseDisconnected Phase = iota
	PhaseConnecting
	PhaseConnected
	PhaseDisconnecting
)

// NavPhase is the state of loading the current directory.
type NavPhase int

const (
	NavIdle NavPhase = iota
	NavLoading
	NavReady
	NavError
)

// PreviewPhase is the state of the preview pane content.
type PreviewPhase int

const (
	PreviewIdle PreviewPhase = iota
	PreviewLoading
	PreviewReady
	PreviewUnsupported
	PreviewError
)

// PreviewKind is the selected previewer.
type PreviewKind int

const (
	PreviewNone PreviewKind = iota
	PreviewText
	PreviewImage
	PreviewVideo
	PreviewAudio
	PreviewOther
)

// PreviewModel is an immutable snapshot published through App.Preview.
type PreviewModel struct {
	Phase     PreviewPhase
	Kind      PreviewKind
	HasEntry  bool
	Path      string
	Name      string
	TypeLabel string
	Size      int64
	Message   string
	Text      string
	// Markdown reports that the previewed text is a Markdown document that
	// the viewer renders as rich text. It is set for ready Markdown text
	// previews (including empty files) and stays false for plain text,
	// errors and unsupported content.
	Markdown bool
	// MarkdownText is the parsed rich text of a non-empty Markdown file.
	// Parsing happens with the background read, once per load; the UI makes
	// a Document from this value on the main thread when it builds the view.
	MarkdownText *richtext.Text
	Truncated    bool
	TextTail     bool
	Empty        bool
	Image        *ui.Bitmap
	ImageWidth   int
	ImageHeight  int
	VideoURL     string
	AudioURL     string
	Token        string
	CanRetry     bool
	CanDownload  bool
}

// BannerKind selects the tone of the persistent banner above the content.
// Passive success, info and warning feedback is published as a Notice instead.
type BannerKind string

const (
	BannerWarning      BannerKind = "warning"
	BannerError        BannerKind = "error"
	BannerDisconnected BannerKind = "disconnected"
)

// BannerAction is an optional action shown by the banner.
type BannerAction string

const (
	ActionNone         BannerAction = ""
	ActionRetryConnect BannerAction = "retry_connect"
	ActionReconnect    BannerAction = "reconnect"
)

// NoticeKind selects the tone of a passive notification.
type NoticeKind string

const (
	NoticeInfo    NoticeKind = "info"
	NoticeSuccess NoticeKind = "success"
	NoticeWarning NoticeKind = "warning"
)

// Notice is a passive, self-dismissing notification. Unlike a Banner it needs
// no user action and never blocks the work area; each window shows every
// sequence at most once. Seq increases on every Notify call so windows can
// tell a new notice from one they already showed. WindowID is empty for an
// app-wide notice; when set, only that browser window shows it.
type Notice struct {
	Seq         uint64
	Kind        NoticeKind
	Title       string
	Description string
	WindowID    string
	ActionLabel string
	RevealPath  string
}

// Banner is a dismissible message above the file area.
type Banner struct {
	Kind    BannerKind
	Message string
	Action  BannerAction
}

// DragCopyState describes the active or recently completed Ctrl+C /
// "复制文件" local staging operation shown in the status bar.
type DragCopyState struct {
	Count     int
	DoneCount int
	Name      string
	Written   int64
	Total     int64
	Ready     bool
	Canceling bool
	Files     []DragOutFile
}

// DownloadState is the active download shown in the status bar.
type DownloadState struct {
	Name         string
	Dest         string
	BatchDir     string
	Index        int
	Count        int
	Written      int64
	Total        int64
	BytesPerSec  float64
	UnknownTotal bool
	Canceling    bool
}

// HostKeyRequest is a pending first-use confirmation for a host key.
type HostKeyRequest struct {
	// WindowID identifies the browser window that initiated the connection
	// attempt. Only that window should present the first-use confirmation.
	WindowID    string
	Host        string
	Port        int
	HostPort    string
	Algorithm   string
	Fingerprint string

	decision chan bool
}

// SecretStore is the small credential interface used by the app. Production
// uses MyGo's Secrets; tests use an in-memory store.
type SecretStore interface {
	Get(key string) (value string, found bool, err error)
	Set(key, value string) error
	Delete(key string) error
}

// Connector opens one SSH/SFTP session. It exists so the app can be tested
// without a real SSH server.
type Connector interface {
	Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (fs remote.FS, closer io.Closer, warning string, err error)
}

// Options configures an App instance.
type Options struct {
	ConfigPath     string
	KnownHostsPath string
	Secrets        SecretStore
	Connector      Connector
	Logger         *log.Logger
	DialTimeout    time.Duration
	Stream         *stream.Service // optional; tests may supply one
	// Thumbnails is the optional list-thumbnail helper provider. Nil means
	// the feature is unavailable; the default browsing path stays pure SFTP.
	Thumbnails thumbhelper.Provider
	// ThumbnailSettings overrides the optional config.json budget in tests.
	ThumbnailSettings thumbhelper.Settings
	// Updater optionally enables signed/silent self-updates. Nil disables
	// update checks (used by unit tests and builds without an updater).
	Updater UpdateClient
	// BuildInfo supplies compile-time version/commit metadata and repo links.
	BuildInfo buildinfo.Metadata
	// UpdateInitialDelay and UpdateCheckInterval tune background checks.
	// Zero values use safe production defaults (8 s and 6 h).
	UpdateInitialDelay  time.Duration
	UpdateCheckInterval time.Duration
	// EnableMemoryTrim enables debounced off-UI-thread debug.FreeOSMemory()
	// calls after large transient allocations or viewer/tab teardowns.
	EnableMemoryTrim bool
}

type sessionCreds struct {
	password   string
	passphrase string
}

// The cohesive state groups below are embedded in App so existing field access
// stays unchanged while App itself only composes the major subsystems. They are
// owned by the UI thread unless noted; background work never mutates them
// directly.
type sessionRuntime struct {
	gen             uint64
	connCtx         context.Context
	connCancel      context.CancelFunc
	sessionFS       remote.FS
	sessionCloser   io.Closer
	activeProfile   *config.Connection
	activeCreds     sessionCreds
	retryProfile    *config.Connection
	retryCreds      sessionCreds
	retryResume     string
	sessionKeyBytes []byte
	sessionKeyType  string
	// autoConnectAttempted makes startup auto-connect a once-per-process
	// action, even when the first window view is rebuilt.
	autoConnectAttempted bool
	noticeSeq            uint64
}

type downloadRuntime struct {
	downloadCancel context.CancelFunc
	downloadID     uint64
}

type thumbnailRuntime struct {
	thumbProvider   thumbhelper.Provider
	thumbSettings   thumbhelper.Settings
	thumbSession    thumbhelper.Session
	thumbStatus     ThumbnailStatus
	thumbEpoch      uint64
	thumbActive     bool
	thumbStarting   bool
	thumbVisible      map[uint64]*thumbVisibleRow
	thumbVisibleByKey map[thumbCacheKey]int
	thumbSignals      map[thumbCacheKey]*ui.Signal[ThumbnailView]
	thumbJobs         map[thumbCacheKey]*thumbJob
	thumbCache      map[thumbCacheKey]*thumbCached
	thumbFailed     map[thumbCacheKey]uint64
	thumbCacheBytes int64
	thumbUseSeq     uint64
	thumbNextView   uint64
	thumbRunning    int
	thumbRevision   uint64
	videoWarmups    *videoWarmupStore
}

type dragRuntime struct {
	dragStage  *dragStager
	copyCancel context.CancelFunc
	copySeq    uint64
}

type uploadRuntime struct {
	uploadActive *uploadBatch
	uploadQueue  []*uploadBatch
	uploadSeq    uint64
}

type shellRuntime struct {
	shells      map[string]*ShellSession
	shellSeq    int
	shellOpen   func(*ShellSession)
	shellClosed func(*ShellSession)
}

type windowRuntime struct {
	// windows holds every open browser window in creation order. All browser
	// windows are peers; the first one exists so the application always starts
	// with somewhere to browse.
	windows       []*BrowserWindow
	legacyTab     *BrowserTab
	lastSelection []string
	// quickAccessProfile is the ID of the profile whose Quick Access pins
	// QuickAccessPaths currently shows. It follows the active profile on
	// connect and is retained across disconnect so pins can be shown disabled.
	quickAccessProfile string
	nextID             int
}

type previewRuntime struct {
	// Independent preview viewer windows.
	viewers        map[string]*Viewer
	viewerByPath   map[string]*Viewer
	previewPending map[string]*previewProbe
	previewBatches map[*previewBatch]struct{}
	previewSlots   chan struct{}
	previewEpoch   atomic.Uint64
	viewerSeq      int
	viewerOpened   func(v *Viewer, created bool)
	viewerClosed   func(v *Viewer)
}

// App owns the connection, navigation, preview and download state. All methods
// that change signals must be called on the UI thread (or in tests, on the
// thread pumping posted work). Background work reports through post.
type App struct {
	sessionRuntime
	downloadRuntime
	thumbnailRuntime
	dragRuntime
	uploadRuntime
	shellRuntime
	windowRuntime
	previewRuntime
	updateRuntime
	memTrimRuntime

	logger         *log.Logger
	cfgPath        string
	knownHostsPath string
	dialTimeout    time.Duration
	cfg            config.Config
	secrets        SecretStore
	connector      Connector
	rootCtx        context.Context
	rootCancel     context.CancelFunc
	stream         *stream.Service

	dispatchMu sync.RWMutex
	post       func(func())
	after      func(time.Duration, func()) func()
	closed     bool

	// Public reactive state read by the UI.
	Profiles            *ui.Signal[[]config.Connection]
	LastConnectionID    *ui.Signal[string]
	DefaultConnectionID *ui.Signal[string]
	Phase               *ui.Signal[Phase]
	ActiveProfile       *ui.Signal[*config.Connection]
	HomePath            *ui.Signal[string]
	// QuickAccessPaths holds the pinned directories of the profile whose
	// Quick Access is displayed (the active connection's profile; after a
	// disconnect the last shown profile's pins stay listed, disabled in UI).
	QuickAccessPaths *ui.Signal[[]string]
	// Compatibility signals for the legacy single-tab API. They point at the
	// legacy tab's own signals (see bindLegacyTab) and are rebound when that
	// tab is closed or moved to another window.
	CurrentPath       *ui.Signal[string]
	Entries           *ui.Signal[[]remote.Entry]
	NavPhase          *ui.Signal[NavPhase]
	NavError          *ui.Signal[string]
	ShowHidden        *ui.Signal[bool]
	TableLayout       *ui.Signal[ui.TableLayout]
	Selected          *ui.Set[string]
	Download          *ui.Signal[*DownloadState]
	DragCopy          *ui.Signal[*DragCopyState]
	Upload            *ui.Signal[*UploadState]
	UploadPrompt      *ui.Signal[*UploadPrompt]
	Banner            *ui.Signal[*Banner]
	Notice            *ui.Signal[*Notice]
	ThumbnailState        *ui.Signal[ThumbnailStatus]
	ThumbnailQuality      *ui.Signal[string]
	ThumbnailRevision     *ui.Signal[uint64]
	HelperPromptDismissed *ui.Signal[bool]
	UpdateState           *ui.Signal[UpdateStatus]
	PendingHostKey    *ui.Signal[*HostKeyRequest]
	CanBack           *ui.Signal[bool]
	CanForward        *ui.Signal[bool]
	RetryAvailable    *ui.Signal[bool]
	Dropped           *ui.Signal[bool]

	background   sync.WaitGroup
	shutdownOnce sync.Once
}

// New loads configuration and constructs the app. It does not start a
// connection.
func New(opts Options) (*App, error) {
	if opts.Secrets == nil {
		return nil, errors.New("app: a secret store is required")
	}
	if opts.Connector == nil {
		return nil, errors.New("app: a connector is required")
	}
	if opts.ConfigPath == "" {
		return nil, errors.New("app: a config path is required")
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 15 * time.Second
	}
	svc := opts.Stream
	if svc == nil {
		var err error
		svc, err = stream.New()
		if err != nil {
			return nil, err
		}
	}

	cfg, warning, loadErr := config.Load(opts.ConfigPath)
	if warning == "" && loadErr != nil {
		warning = "配置无法读取，已使用默认配置"
	}
	if warning == "" && cfg.LastConnectionID != "" {
		if _, ok := profileByID(cfg.Connections, cfg.LastConnectionID); !ok {
			cfg.LastConnectionID = ""
		}
	}
	if warning == "" && cfg.DefaultConnectionID != "" {
		if _, ok := profileByID(cfg.Connections, cfg.DefaultConnectionID); !ok {
			cfg.DefaultConnectionID = ""
		}
	}

	layout := parseTableLayout(cfg.TableColumns)
	profiles := append([]config.Connection(nil), cfg.Connections...)
	if profiles == nil {
		profiles = []config.Connection{}
	}

	a := &App{
		logger:              opts.Logger,
		cfgPath:             opts.ConfigPath,
		knownHostsPath:      opts.KnownHostsPath,
		dialTimeout:         opts.DialTimeout,
		cfg:                 cfg,
		secrets:             opts.Secrets,
		connector:           opts.Connector,
		stream:              svc,
		Profiles:            ui.NewSignalFunc(profiles, slices.Equal),
		LastConnectionID:    ui.NewSignal(cfg.LastConnectionID),
		DefaultConnectionID: ui.NewSignal(cfg.DefaultConnectionID),
		Phase:               ui.NewSignal(PhaseDisconnected),
		ActiveProfile:       ui.NewSignal[*config.Connection](nil),
		HomePath:            ui.NewSignal(""),
		QuickAccessPaths:    ui.NewSignalFunc([]string{}, slices.Equal),
		ShowHidden:          ui.NewSignal(cfg.ShowHidden),
		TableLayout:         ui.NewSignalFunc(layout, ui.TableLayout.Equal),
		Download:            ui.NewSignal[*DownloadState](nil),
		DragCopy:            ui.NewSignal[*DragCopyState](nil),
		Upload:              ui.NewSignal[*UploadState](nil),
		UploadPrompt:        ui.NewSignal[*UploadPrompt](nil),
		Banner:              ui.NewSignal[*Banner](nil),
		Notice:              ui.NewSignal[*Notice](nil),
		ThumbnailState:        ui.NewSignal(ThumbnailStatus{}),
		ThumbnailQuality:      ui.NewSignal(config.ThumbnailQualityMedium),
		ThumbnailRevision:     ui.NewSignal(uint64(0)),
		HelperPromptDismissed: ui.NewSignal(cfg.HelperPromptDismissed),
		UpdateState:           ui.NewSignal(UpdateStatus{}),
		PendingHostKey:      ui.NewSignal[*HostKeyRequest](nil),
		RetryAvailable:      ui.NewSignal(false),
		Dropped:             ui.NewSignal(false),
	}
	a.viewers = make(map[string]*Viewer)
	a.viewerByPath = make(map[string]*Viewer)
	a.previewPending = make(map[string]*previewProbe)
	a.previewBatches = make(map[*previewBatch]struct{})
	a.previewSlots = make(chan struct{}, previewTaskSlots)
	a.thumbProvider = opts.Thumbnails
	a.dragStage = newDragStager()
	a.shells = make(map[string]*ShellSession)
	thumbSettings, thumbErr := thumbnailSettingsFromConfig(cfg.Thumbnail, opts.ThumbnailSettings)
	thumbQuality := config.ThumbnailQualityMedium
	if cfg.Thumbnail != nil {
		thumbQuality = config.NormalizeThumbnailQuality(cfg.Thumbnail.Quality)
	}
	if thumbErr != nil {
		thumbSettings = thumbhelper.DefaultSettings()
		thumbQuality = config.ThumbnailQualityMedium
		a.logf("thumbnail settings invalid, using defaults: %v", thumbErr)
	}
	a.thumbSettings = thumbSettings
	a.ThumbnailQuality.Set(thumbQuality)
	a.initThumbnails()
	// Before the first connection, show the last used saved profile's pins so
	// they are discoverable (the sidebar keeps them disabled until connected).
	if id := cfg.LastConnectionID; id != "" {
		if _, ok := a.ConnectionByID(id); ok {
			a.quickAccessProfile = id
			a.publishQuickAccess()
		}
	}
	firstWindow := newBrowserWindow(a)
	first := newBrowserTab(a)
	first.window = firstWindow
	firstWindow.Tabs.Set([]*BrowserTab{first})
	firstWindow.Active.Set(0)
	a.windows = append(a.windows, firstWindow)
	a.bindLegacyTab(first)
	a.post = func(fn func()) { fn() }
	a.after = func(d time.Duration, fn func()) func() {
		t := time.AfterFunc(d, fn)
		return func() { t.Stop() }
	}
	a.rootCtx, a.rootCancel = context.WithCancel(context.Background())
	a.initMemoryTrim(opts.EnableMemoryTrim)
	a.initUpdater(opts)
	if warning != "" {
		a.Notify(NoticeWarning, warning, "")
	}
	svc.SetErrorHandler(func(token string, err error) {
		a.dispatch(func() {
			if a.closed || token == "" {
				return
			}
			v := a.viewerByToken(token)
			if v == nil {
				return
			}
			if remote.IsDisconnect(err) {
				a.handleTransportError(a.gen, err)
			} else if remote.KindOf(err) != remote.KindCanceled {
				v.PlaybackFailed(token, err)
			}
		})
	})
	if loadErr != nil {
		a.logf("config load warning: %v", loadErr)
	}
	a.logf("config loaded: %d connection(s)", len(a.cfg.Connections))
	return a, nil
}

func idlePreview() *PreviewModel {
	return &PreviewModel{Phase: PreviewIdle, Kind: PreviewNone, Message: "选择一个文件以预览"}
}

func parseTableLayout(raw json.RawMessage) ui.TableLayout {
	var layout ui.TableLayout
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &layout)
	}
	if layout.Widths == nil {
		layout.Widths = map[string]float32{}
	}
	return layout
}

// Attach installs the UI's main-thread dispatcher and timer. Production uses
// the window manager to keep them on a live browser window and calls this
// again with a survivor when that host closes. Call before user interaction.
func (a *App) Attach(post func(func()), after func(time.Duration, func()) func()) {
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	if post != nil {
		a.post = post
	}
	if after != nil {
		a.after = after
	}
}

func (a *App) dispatch(fn func()) {
	a.dispatchMu.RLock()
	post := a.post
	a.dispatchMu.RUnlock()
	post(fn)
}

func (a *App) logf(format string, args ...any) {
	if a.logger != nil {
		a.logger.Printf(format, args...)
	}
}

func (a *App) setBanner(kind BannerKind, message string, action BannerAction) {
	if message == "" {
		return
	}
	a.Banner.Set(&Banner{Kind: kind, Message: message, Action: action})
}

// Notify publishes a passive notice for the app's windows to show in their
// bottom-right corner. It must be called on the UI thread; background work
// reaches it through dispatch. Each call gets a new sequence, even when the
// text repeats, so one event is shown at most once per window.
func (a *App) Notify(kind NoticeKind, title, description string) {
	a.notifyWindow("", kind, title, description)
}

// notifyWindow publishes a notice for one browser window, or app-wide when
// windowID is empty. Background work reaches it only through dispatch.
func (a *App) notifyWindow(windowID string, kind NoticeKind, title, description string) {
	a.notifyWindowAction(windowID, kind, title, description, "", "")
}

func (a *App) notifyWindowAction(windowID string, kind NoticeKind, title, description, actionLabel, revealPath string) {
	if a.closed || title == "" {
		return
	}
	switch kind {
	case NoticeSuccess, NoticeWarning, NoticeInfo:
	default:
		kind = NoticeInfo
	}
	a.noticeSeq++
	a.Notice.Set(&Notice{
		Seq:         a.noticeSeq,
		Kind:        kind,
		Title:       title,
		Description: description,
		WindowID:    windowID,
		ActionLabel: actionLabel,
		RevealPath:  revealPath,
	})
}

// ShowError shows a dismissible error banner for UI-level failures such as a
// native file dialog failing to open.
func (a *App) ShowError(message string) {
	if a.closed || message == "" {
		return
	}
	a.setBanner(BannerError, message, ActionNone)
}

// DismissBanner closes the current banner.
func (a *App) DismissBanner() {
	a.Banner.Set(nil)
}

// SessionGen returns the current connection generation. Background actions
// captured in an earlier generation (for example a save dialog opened before
// reconnecting) can compare it with App methods that take an explicit gen.
func (a *App) SessionGen() uint64 {
	if a == nil {
		return 0
	}
	return a.gen
}

// RunBannerAction invokes the action attached to the current banner using the
// first browser window as the initiating window.
func (a *App) RunBannerAction() {
	a.RunBannerActionForWindow(a.firstBrowserWindowID())
}

// RunBannerActionForWindow invokes the action attached to the current banner
// and attributes any resulting connection prompt to windowID.
func (a *App) RunBannerActionForWindow(windowID string) {
	b := a.Banner.Peek()
	if b == nil {
		return
	}
	switch b.Action {
	case ActionRetryConnect, ActionReconnect:
		_ = a.ReconnectForWindow(windowID)
	}
}

func (a *App) publishProfiles() {
	profiles := append([]config.Connection(nil), a.cfg.Connections...)
	if profiles == nil {
		profiles = []config.Connection{}
	}
	a.Profiles.Set(profiles)
	a.LastConnectionID.Set(a.cfg.LastConnectionID)
	a.DefaultConnectionID.Set(a.cfg.DefaultConnectionID)
}

func (a *App) persistConfig() error {
	return config.Save(a.cfgPath, a.cfg)
}

func (a *App) savePreference(context string) {
	if err := a.persistConfig(); err != nil {
		a.logf("save config (%s): %v", context, err)
		a.Notify(NoticeWarning, "无法保存设置："+err.Error(), "")
	}
}

// VideoAudioPref returns the persisted video preview volume (0..1) and muted
// state. The default volume is 0.8 and unmuted.
func (a *App) VideoAudioPref() (volume float64, muted bool) {
	volume = 0.8
	if a == nil {
		return volume, false
	}
	if a.cfg.VideoVolume != nil {
		v := *a.cfg.VideoVolume
		if math.IsNaN(v) || math.IsInf(v, 0) {
			v = 0.8
		} else if v < 0 {
			v = 0
		} else if v > 1 {
			v = 1
		}
		volume = v
	}
	return volume, a.cfg.VideoMuted
}

// SetVideoAudioPref persists the user's video preview volume and muted state.
func (a *App) SetVideoAudioPref(volume float64, muted bool) {
	if a == nil || a.closed || math.IsNaN(volume) || math.IsInf(volume, 0) {
		return
	}
	if volume < 0 {
		volume = 0
	} else if volume > 1 {
		volume = 1
	}
	changed := a.cfg.VideoVolume == nil || *a.cfg.VideoVolume != volume || a.cfg.VideoMuted != muted
	if !changed {
		return
	}
	v := volume
	a.cfg.VideoVolume = &v
	a.cfg.VideoMuted = muted
	a.savePreference("video_audio")
}

// LastDownloadDir returns the last local directory chosen in the Save dialog.
func (a *App) LastDownloadDir() string {
	if a == nil {
		return ""
	}
	return a.cfg.LastDownloadDir
}

// SetLastDownloadDir persists the last local directory chosen in the Save dialog.
func (a *App) SetLastDownloadDir(dir string) {
	if a == nil || a.closed || dir == "" || a.cfg.LastDownloadDir == dir {
		return
	}
	a.cfg.LastDownloadDir = dir
	a.savePreference("last_download_dir")
}

// DismissHelperPrompt permanently hides the optional helper discovery banner.
func (a *App) DismissHelperPrompt() {
	if a == nil || a.closed || a.cfg.HelperPromptDismissed {
		return
	}
	a.cfg.HelperPromptDismissed = true
	if a.HelperPromptDismissed != nil {
		a.HelperPromptDismissed.Set(true)
	}
	a.savePreference("helper_prompt_dismissed")
}

// ActiveBusySummary returns a human-readable Chinese summary of active
// transfers or open interactive shells that would be interrupted by
// disconnecting or closing the last browser window. Returns "" when idle.
func (a *App) ActiveBusySummary() string {
	if a == nil {
		return ""
	}
	var parts []string
	if a.Upload != nil && a.Upload.Peek() != nil {
		parts = append(parts, "正在进行的上传任务")
	}
	if a.Download != nil && a.Download.Peek() != nil {
		parts = append(parts, "正在进行的下载任务")
	}
	if a.DragCopy != nil {
		if dc := a.DragCopy.Peek(); dc != nil && !dc.Ready {
			parts = append(parts, "正在准备复制的文件")
		}
	}
	if n := a.ActiveShellCount(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d 个远程 Shell 窗口", n))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "、")
}

// ConnectionByID returns the saved connection profile.
func (a *App) ConnectionByID(id string) (config.Connection, bool) {
	return profileByID(a.cfg.Connections, id)
}

// InitialConnection returns the last used saved connection, if it still exists.
func (a *App) InitialConnection() (config.Connection, bool) {
	return a.ConnectionByID(a.cfg.LastConnectionID)
}

func profileIndex(connections []config.Connection, id string) int {
	if id == "" {
		return -1
	}
	for i := range connections {
		if connections[i].ID == id {
			return i
		}
	}
	return -1
}

func profileByID(connections []config.Connection, id string) (config.Connection, bool) {
	idx := profileIndex(connections, id)
	if idx < 0 {
		return config.Connection{}, false
	}
	return connections[idx], true
}

// SavedSecrets reports which credentials currently exist for a profile, for
// the "saved, leave blank to reuse" placeholder.
type SavedSecrets struct {
	Password   bool
	Passphrase bool
}

func (a *App) HasSavedSecret(c config.Connection) SavedSecrets {
	var out SavedSecrets
	if c.ID == "" || !c.RememberSecret {
		return out
	}
	pwKey, ppKey := config.SecretKeys(c.ID)
	if value, found, err := a.secrets.Get(pwKey); err == nil && found && value != "" {
		out.Password = true
	}
	if value, found, err := a.secrets.Get(ppKey); err == nil && found && value != "" {
		out.Passphrase = true
	}
	return out
}

// Shutdown cancels all background work, closes the SSH/SFTP session, stops the
// stream listener and removes any partial download. It is safe to call more
// than once and does not write UI signals.
func (a *App) Shutdown() {
	a.shutdownOnce.Do(func() {
		a.closed = true
		a.gen++
		// Advance previewEpoch before stopUpdater cancels rootCtx so queued
		// preview tasks cannot slip past acquirePreviewSlot ahead of teardown.
		a.invalidatePreviewWork()
		a.stopMemoryTrim()
		a.stopUpdater()
		a.teardownSession(true)
		done := make(chan struct{})
		go func() {
			a.background.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			a.logf("shutdown: background cleanup timed out")
		}
		a.cleanupDragStaging()
		a.logf("shutdown complete")
	})
}
