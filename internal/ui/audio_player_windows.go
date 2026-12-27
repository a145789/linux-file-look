//go:build windows && amd64

package ui

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	mgo "github.com/egoist/mygo/ui"
)

// On Windows amd64, play audio streams with Media Foundation's IMFMediaEngine
// in audio-only mode (MF_MEDIA_ENGINE_AUDIOONLY = 0x0001). Unlike the video
// engine, no D3D11/DXGI device is created and readiness does not wait for a
// native video frame size.
//
// GUIDs, COM vtable indices, event IDs and amd64 float64 ABI calls mirror
// github.com/egoist/mygo/ui/video (mf_windows.go / float_windows_amd64.go).

const (
	mfAudioEngineAudioOnly = 0x0001
	mfAudioPollInterval    = 200 * time.Millisecond
)

// COM vtable indices matching MyGo's mf_windows.go.
const (
	mfAudioComRelease            = 2
	mfAudioAttrSetUnknown        = 27
	mfAudioFactoryCreateInstance = 3

	mfAudioEngineSetSource      = 6
	mfAudioEngineIsSeeking      = 15
	mfAudioEngineGetCurrentTime = 16
	mfAudioEngineSetCurrentTime = 17
	mfAudioEngineGetDuration    = 19
	mfAudioEngineIsPaused       = 20
	mfAudioEngineIsEnded        = 27
	mfAudioEnginePlay           = 32
	mfAudioEnginePause          = 33
	mfAudioEngineSetMuted       = 35
	mfAudioEngineSetVolume      = 37
	mfAudioEngineShutdown       = 42
)

// Media Foundation MF_MEDIA_ENGINE_EVENT codes.
const (
	mfAudioEventError            = 5
	mfAudioEventLoadedMetadata   = 10
	mfAudioEventLoadedData       = 11
	mfAudioEventWaiting          = 12
	mfAudioEventPlaying          = 13
	mfAudioEventCanPlay          = 14
	mfAudioEventCanPlayThrough   = 15
	mfAudioEventSeeked           = 17
	mfAudioEventEnded            = 19
	mfAudioEventDurationChange   = 21
	mfAudioEventBufferingStarted = 1003
	mfAudioEventBufferingEnded   = 1004
)

var (
	mfAudioOnce sync.Once
	mfAudioErr  error

	mfAudioPlat     *syscall.LazyDLL
	mfAudioOle32    *syscall.LazyDLL
	mfAudioOleAut32 *syscall.LazyDLL

	procMFAudioStartup           *syscall.LazyProc
	procMFAudioCreateAttributes  *syscall.LazyProc
	procMFAudioCoInitializeEx    *syscall.LazyProc
	procMFAudioCoCreateInstance  *syscall.LazyProc
	procMFAudioCoTaskMemAlloc    *syscall.LazyProc
	procMFAudioCoTaskMemFree     *syscall.LazyProc
	procMFAudioSysAllocString    *syscall.LazyProc
	procMFAudioSysFreeString     *syscall.LazyProc

	mfAudioNotifyVtbl [4]uintptr
	mfAudioEngines    sync.Map // uint64 -> *mfAudioPlayer
	mfAudioLastID     atomic.Uint64
)

var (
	mfAudioCLSIDFactory = winGUID{0xb44392da, 0x499b, 0x446b, [8]byte{0xa4, 0xcb, 0x00, 0x5f, 0xea, 0xd0, 0xe6, 0xd5}}
	mfAudioIIDFactory   = winGUID{0x4d645ace, 0x26aa, 0x4688, [8]byte{0x9b, 0xe1, 0xdf, 0x35, 0x16, 0x99, 0x0b, 0x93}}
	mfAudioIIDNotify    = winGUID{0xfee7c112, 0xe776, 0x42b5, [8]byte{0x9b, 0xbf, 0x00, 0x48, 0x52, 0x4e, 0x2b, 0xd5}}
	mfAudioIIDUnknown   = winGUID{0, 0, 0, [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	mfAudioAttrCallback = winGUID{0xc60381b8, 0x83a4, 0x41f8, [8]byte{0xa3, 0xd0, 0xde, 0x05, 0x07, 0x68, 0x49, 0xa9}}
)

func mfAudioSystemDLL(name string) *syscall.LazyDLL {
	var buf [260]uint16
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW")
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n > 0 && n < uintptr(len(buf)) {
		return syscall.NewLazyDLL(syscall.UTF16ToString(buf[:n]) + `\` + name)
	}
	return syscall.NewLazyDLL(name)
}

func mfAudioFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func mfAudioCPtr(a uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&a)) }

func mfAudioMethod(obj uintptr, i int) uintptr {
	vtbl := *(*uintptr)(mfAudioCPtr(obj))
	return *(*uintptr)(mfAudioCPtr(vtbl + uintptr(i)*unsafe.Sizeof(uintptr(0))))
}

//go:uintptrescapes
func mfAudioCall(obj uintptr, i int, args ...uintptr) uintptr {
	fn := mfAudioMethod(obj, i)
	a := make([]uintptr, 0, len(args)+1)
	a = append(a, obj)
	a = append(a, args...)
	r, _, _ := syscall.SyscallN(fn, a...)
	return r
}

func mfAudioCallSetDouble(obj uintptr, i int, v float64) uintptr {
	r, _, _ := syscall.SyscallN(mfAudioMethod(obj, i), obj, uintptr(math.Float64bits(v)))
	return r
}

func mfAudioCallGetDouble(obj uintptr, i int) float64 {
	_, r2, _ := syscall.SyscallN(mfAudioMethod(obj, i), obj)
	return math.Float64frombits(uint64(r2))
}

func mfAudioRelease(p *uintptr) {
	if *p != 0 {
		mfAudioCall(*p, mfAudioComRelease)
		*p = 0
	}
}

func mfAudioBoolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

func loadMFAudio() error {
	mfAudioOnce.Do(func() {
		mfAudioPlat = mfAudioSystemDLL("mfplat.dll")
		mfAudioOle32 = mfAudioSystemDLL("ole32.dll")
		mfAudioOleAut32 = mfAudioSystemDLL("oleaut32.dll")

		procMFAudioStartup = mfAudioPlat.NewProc("MFStartup")
		procMFAudioCreateAttributes = mfAudioPlat.NewProc("MFCreateAttributes")
		procMFAudioCoInitializeEx = mfAudioOle32.NewProc("CoInitializeEx")
		procMFAudioCoCreateInstance = mfAudioOle32.NewProc("CoCreateInstance")
		procMFAudioCoTaskMemAlloc = mfAudioOle32.NewProc("CoTaskMemAlloc")
		procMFAudioCoTaskMemFree = mfAudioOle32.NewProc("CoTaskMemFree")
		procMFAudioSysAllocString = mfAudioOleAut32.NewProc("SysAllocString")
		procMFAudioSysFreeString = mfAudioOleAut32.NewProc("SysFreeString")

		for _, p := range []*syscall.LazyProc{
			procMFAudioStartup,
			procMFAudioCreateAttributes,
			procMFAudioCoInitializeEx,
			procMFAudioCoCreateInstance,
			procMFAudioCoTaskMemAlloc,
			procMFAudioCoTaskMemFree,
			procMFAudioSysAllocString,
			procMFAudioSysFreeString,
		} {
			if err := p.Find(); err != nil {
				mfAudioErr = fmt.Errorf("audio: Media Foundation 不可用: %w", err)
				return
			}
		}
		const mfVersion, mfStartupFull = 0x00020070, 0
		if hr, _, _ := procMFAudioStartup.Call(mfVersion, mfStartupFull); mfAudioFailed(hr) {
			mfAudioErr = fmt.Errorf("audio: MFStartup: %#x", uint32(hr))
			return
		}
		mfAudioNotifyVtbl = [4]uintptr{
			syscall.NewCallback(mfAudioNotifyQueryInterface),
			syscall.NewCallback(mfAudioNotifyAddRef),
			syscall.NewCallback(mfAudioNotifyAddRef), // Release: freed by mfAudioPlayer.Close
			syscall.NewCallback(mfAudioNotifyEvent),
		}
	})
	return mfAudioErr
}

func mfAudioNotifyQueryInterface(this, riid, out uintptr) uintptr {
	g := *(*winGUID)(mfAudioCPtr(riid))
	if g == mfAudioIIDUnknown || g == mfAudioIIDNotify {
		*(*uintptr)(mfAudioCPtr(out)) = this
		return 0
	}
	*(*uintptr)(mfAudioCPtr(out)) = 0
	return 0x80004002 // E_NOINTERFACE
}

func mfAudioNotifyAddRef(this uintptr) uintptr { return 1 }

func mfAudioNotifyEvent(this, event, param1, param2 uintptr) uintptr {
	id := *(*uint64)(mfAudioCPtr(this + unsafe.Sizeof(uintptr(0))))
	if v, ok := mfAudioEngines.Load(id); ok {
		v.(*mfAudioPlayer).onEvent(uint32(event), param1, uint32(param2))
	}
	return 0
}

type mfAudioStatus struct {
	ready     bool
	playing   bool
	buffering bool
	ended     bool
	muted     bool
	duration  time.Duration
	volume    float64
}

type mfAudioPlayer struct {
	id     uint64
	ctx    *mgo.Context
	engine uintptr // IMFMediaEngine
	notify uintptr // IMFMediaEngineNotify allocated via CoTaskMemAlloc

	closed atomic.Bool

	// Reactive state updated strictly on the UI thread.
	status *mgo.Signal[mfAudioStatus]
	pos    *mgo.Signal[time.Duration]
	errSig *mgo.Signal[error]

	// UI-thread-only timer and seek tracking.
	pollCancel func()
	seeking    bool
	seekTarget time.Duration
}

func openSystemAudioURL(url string) (audioPlayer, error) {
	if err := loadMFAudio(); err != nil {
		return nil, err
	}
	ctx := mgo.Current()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	procMFAudioCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED

	p := &mfAudioPlayer{
		id:  mfAudioLastID.Add(1),
		ctx: ctx,
		status: mgo.NewSignalFunc(mfAudioStatus{
			volume: previewDefaultVolume,
		}, func(a, b mfAudioStatus) bool { return a == b }).OwnedWrite(),
		pos: mgo.NewSignal(time.Duration(0)).OwnedWrite(),
		errSig: mgo.NewSignalFunc(error(nil), func(a, b error) bool {
			return a == b
		}).OwnedWrite(),
	}
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()

	n, _, _ := procMFAudioCoTaskMemAlloc.Call(2 * unsafe.Sizeof(uintptr(0)))
	if n == 0 {
		return nil, errors.New("audio: out of memory")
	}
	p.notify = n
	*(*uintptr)(mfAudioCPtr(n)) = uintptr(unsafe.Pointer(&mfAudioNotifyVtbl))
	*(*uint64)(mfAudioCPtr(n + unsafe.Sizeof(uintptr(0)))) = p.id
	mfAudioEngines.Store(p.id, p)

	var attrs, factory uintptr
	if hr, _, _ := procMFAudioCreateAttributes.Call(uintptr(unsafe.Pointer(&attrs)), 1); mfAudioFailed(hr) {
		return nil, fmt.Errorf("audio: MFCreateAttributes: %#x", uint32(hr))
	}
	defer mfAudioRelease(&attrs)
	if hr := mfAudioCall(attrs, mfAudioAttrSetUnknown, uintptr(unsafe.Pointer(&mfAudioAttrCallback)), p.notify); mfAudioFailed(hr) {
		return nil, fmt.Errorf("audio: SetUnknown(callback): %#x", uint32(hr))
	}

	const clsctxInprocServer = 1
	if hr, _, _ := procMFAudioCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&mfAudioCLSIDFactory)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&mfAudioIIDFactory)),
		uintptr(unsafe.Pointer(&factory)),
	); mfAudioFailed(hr) {
		return nil, fmt.Errorf("audio: no media engine: %#x", uint32(hr))
	}
	defer mfAudioRelease(&factory)

	if hr := mfAudioCall(factory, mfAudioFactoryCreateInstance, mfAudioEngineAudioOnly, attrs, uintptr(unsafe.Pointer(&p.engine))); mfAudioFailed(hr) {
		return nil, fmt.Errorf("audio: CreateInstance: %#x", uint32(hr))
	}

	srcPtr, err := syscall.UTF16PtrFromString(url)
	if err != nil {
		return nil, fmt.Errorf("audio: invalid URL: %w", err)
	}
	bstr, _, _ := procMFAudioSysAllocString.Call(uintptr(unsafe.Pointer(srcPtr)))
	if bstr == 0 {
		return nil, errors.New("audio: SysAllocString out of memory")
	}
	hr := mfAudioCall(p.engine, mfAudioEngineSetSource, bstr)
	procMFAudioSysFreeString.Call(bstr)
	if mfAudioFailed(hr) {
		return nil, fmt.Errorf("audio: cannot open %s: %#x", url, uint32(hr))
	}

	ok = true
	p.Play()
	return p, nil
}

// onEvent is invoked on a Media Foundation worker thread. It must never touch
// signals or COM objects directly; it guards against closed state and posts to
// the UI thread.
func (p *mfAudioPlayer) onEvent(event uint32, param1 uintptr, param2 uint32) {
	if p.closed.Load() {
		return
	}
	switch event {
	case mfAudioEventError,
		mfAudioEventLoadedMetadata,
		mfAudioEventLoadedData,
		mfAudioEventWaiting,
		mfAudioEventPlaying,
		mfAudioEventCanPlay,
		mfAudioEventCanPlayThrough,
		mfAudioEventSeeked,
		mfAudioEventEnded,
		mfAudioEventDurationChange,
		mfAudioEventBufferingStarted,
		mfAudioEventBufferingEnded:
	default:
		return
	}
	p.ctx.Post(func() {
		if p.closed.Load() {
			return
		}
		p.handleEvent(event, param1, param2)
	})
}

func (p *mfAudioPlayer) handleEvent(event uint32, param1 uintptr, param2 uint32) {
	st := p.status.Peek()
	switch event {
	case mfAudioEventError:
		st.playing = false
		st.buffering = false
		p.status.Set(st)
		p.stopPoll()
		p.errSig.Set(fmt.Errorf("audio: Media Foundation could not play the audio (error %d, %#x)", param1, param2))
	case mfAudioEventLoadedMetadata:
		st.ready = true
		st.duration = p.readDuration()
		p.status.Set(st)
		p.syncPos()
	case mfAudioEventLoadedData:
		st.ready = true
		st.duration = p.readDuration()
		p.status.Set(st)
		p.syncPos()
	case mfAudioEventDurationChange:
		st.duration = p.readDuration()
		p.status.Set(st)
	case mfAudioEventWaiting:
		if st.ready {
			st.buffering = true
			p.status.Set(st)
		}
	case mfAudioEventCanPlay, mfAudioEventCanPlayThrough:
		st.ready = true
		st.buffering = false
		if d := p.readDuration(); d > 0 {
			st.duration = d
		}
		p.status.Set(st)
	case mfAudioEventBufferingStarted:
		if st.ready && st.playing && !st.ended {
			st.buffering = true
			p.status.Set(st)
		}
	case mfAudioEventBufferingEnded:
		if st.buffering {
			st.buffering = false
			p.status.Set(st)
		}
	case mfAudioEventPlaying:
		st.ready = true
		st.playing = true
		st.buffering = false
		st.ended = false
		if d := p.readDuration(); d > 0 {
			st.duration = d
		}
		p.status.Set(st)
		p.syncPos()
		p.startPoll()
	case mfAudioEventSeeked:
		p.seeking = false
		changed := false
		if st.buffering {
			st.buffering = false
			changed = true
		}
		if d := p.readDuration(); d > 0 {
			st.duration = d
			changed = true
		}
		if changed {
			p.status.Set(st)
		}
		p.syncPos()
	case mfAudioEventEnded:
		p.seeking = false
		st.playing = false
		st.buffering = false
		st.ended = true
		if st.duration > 0 {
			p.pos.Set(st.duration)
		} else {
			p.syncPos()
		}
		p.status.Set(st)
		p.stopPoll()
	}
}

func (p *mfAudioPlayer) readDuration() time.Duration {
	if p.closed.Load() || p.engine == 0 {
		return 0
	}
	d := mfAudioCallGetDouble(p.engine, mfAudioEngineGetDuration)
	if math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
		return 0
	}
	return time.Duration(d * float64(time.Second))
}

func (p *mfAudioPlayer) syncPos() {
	if p.closed.Load() || p.engine == 0 {
		return
	}
	if p.seeking {
		p.pos.Set(p.seekTarget)
		return
	}
	if mfAudioCall(p.engine, mfAudioEngineIsSeeking) != 0 {
		return
	}
	d := mfAudioCallGetDouble(p.engine, mfAudioEngineGetCurrentTime)
	if math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
		return
	}
	p.pos.Set(time.Duration(d * float64(time.Second)))
}

func (p *mfAudioPlayer) startPoll() {
	if p.closed.Load() || p.pollCancel != nil {
		return
	}
	p.pollCancel = p.ctx.After(mfAudioPollInterval, p.onPoll)
}

func (p *mfAudioPlayer) stopPoll() {
	if p.pollCancel != nil {
		p.pollCancel()
		p.pollCancel = nil
	}
}

func (p *mfAudioPlayer) onPoll() {
	p.pollCancel = nil
	if p.closed.Load() || p.engine == 0 {
		return
	}
	st := p.status.Peek()
	changed := false
	if d := p.readDuration(); d != st.duration && d > 0 {
		st.duration = d
		changed = true
	}
	paused := mfAudioCall(p.engine, mfAudioEngineIsPaused) != 0
	ended := mfAudioCall(p.engine, mfAudioEngineIsEnded) != 0
	if ended && !st.ended {
		st.ended = true
		st.playing = false
		st.buffering = false
		changed = true
	} else if !ended && st.playing == paused {
		st.playing = !paused
		changed = true
	}
	if changed {
		p.status.Set(st)
	}
	p.syncPos()
	if st.playing && !st.ended {
		p.startPoll()
	}
}

func (p *mfAudioPlayer) Ready() bool             { return p.status.Get().ready }
func (p *mfAudioPlayer) Playing() bool           { return p.status.Get().playing }
func (p *mfAudioPlayer) Buffering() bool         { return p.status.Get().buffering }
func (p *mfAudioPlayer) Ended() bool             { return p.status.Get().ended }
func (p *mfAudioPlayer) Duration() time.Duration { return p.status.Get().duration }
func (p *mfAudioPlayer) Position() time.Duration { return p.pos.Get() }
func (p *mfAudioPlayer) Volume() float64         { return p.status.Get().volume }
func (p *mfAudioPlayer) Muted() bool             { return p.status.Get().muted }
func (p *mfAudioPlayer) Err() error              { return p.errSig.Get() }

func (p *mfAudioPlayer) Play() {
	if p.closed.Load() || p.engine == 0 {
		return
	}
	st := p.status.Peek()
	if st.ended || mfAudioCall(p.engine, mfAudioEngineIsEnded) != 0 {
		p.seeking = true
		p.seekTarget = 0
		mfAudioCallSetDouble(p.engine, mfAudioEngineSetCurrentTime, 0)
		p.pos.Set(0)
		st.ended = false
	}
	st.playing = true
	p.status.Set(st)
	mfAudioCall(p.engine, mfAudioEnginePlay)
	p.startPoll()
}

func (p *mfAudioPlayer) Pause() {
	if p.closed.Load() || p.engine == 0 {
		return
	}
	mfAudioCall(p.engine, mfAudioEnginePause)
	st := p.status.Peek()
	st.playing = false
	st.buffering = false
	p.status.Set(st)
	p.stopPoll()
	p.syncPos()
}

func (p *mfAudioPlayer) Seek(d time.Duration) {
	if p.closed.Load() || p.engine == 0 {
		return
	}
	if d < 0 {
		d = 0
	}
	st := p.status.Peek()
	if st.duration > 0 && d > st.duration {
		d = st.duration
	}
	if st.ended {
		st.ended = false
		p.status.Set(st)
	}
	p.seeking = true
	p.seekTarget = d
	p.pos.Set(d)
	mfAudioCallSetDouble(p.engine, mfAudioEngineSetCurrentTime, d.Seconds())
}

func (p *mfAudioPlayer) SetVolume(v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	if v < 0 {
		v = 0
	} else if v > 1 {
		v = 1
	}
	st := p.status.Peek()
	st.volume = v
	p.status.Set(st)
	if p.closed.Load() || p.engine == 0 {
		return
	}
	mfAudioCallSetDouble(p.engine, mfAudioEngineSetVolume, v)
}

func (p *mfAudioPlayer) SetMuted(m bool) {
	st := p.status.Peek()
	st.muted = m
	p.status.Set(st)
	if p.closed.Load() || p.engine == 0 {
		return
	}
	mfAudioCall(p.engine, mfAudioEngineSetMuted, mfAudioBoolArg(m))
}

func (p *mfAudioPlayer) Close() {
	if !p.closed.CompareAndSwap(false, true) {
		return
	}
	p.stopPoll()
	mfAudioEngines.Delete(p.id)
	if p.engine != 0 {
		mfAudioCall(p.engine, mfAudioEngineShutdown)
		mfAudioRelease(&p.engine)
	}
	if p.notify != 0 {
		procMFAudioCoTaskMemFree.Call(p.notify)
		p.notify = 0
	}
}
