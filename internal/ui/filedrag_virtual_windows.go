//go:build windows && (amd64 || arm64)

package ui

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// Native Windows OLE virtual-file drag source:
//
//   - CFSTR_FILEDESCRIPTORW describes all selected ordinary files upfront
//     with size and modification time (zero remote I/O while dragging).
//   - CFSTR_FILECONTENTS returns an IStream backed by an MTA apartment worker
//     so Explorer / Desktop streams file bytes asynchronously with the native
//     Windows copy progress dialog, conflict prompts and cancel button, and
//     zero local temporary files.
//   - IDataObjectAsyncCapability signals Explorer to run the copy on a
//     background thread and keep the data object alive until EndOperation.
//   - CFSTR_PREFERREDDROPEFFECT advertises DROPEFFECT_COPY.
//   - IDragSourceHelper attaches a crisp translucent file-card preview image
//     (with a count badge for multi-file drags).
//
// All COM vtables are created once in sync.Once to stay well under Go's
// Windows callback table limit.

const (
	vSOK                 = 0x00000000
	vSFalse              = 0x00000001
	vENoInterface        = 0x80004002
	vEAbort              = 0x80004004
	vEFail               = 0x80004005
	vEInvalidArg         = 0x80070057
	vEOutOfMemory        = 0x8007000E
	vENotImpl            = 0x80004001
	vDVFormatEtc         = 0x80040064
	vDataSSameFormatEtc  = 0x00040130
	vOLEEAdviseNotSupp   = 0x80040003
	vStgEReadFault       = 0x8003001E
	vStgEInvalidFunction = 0x80030001
	vDragDropDrop        = 0x00040100
	vDragDropCancel      = 0x00040101
	vDragDefaultCursors  = 0x00040102

	vAspectContent = 1
	vTymedHGlobal  = 1
	vTymedStream   = 4
	vDropEffectCop = 1

	vGmemMoveable = 0x0002
	vGmemZeroInit = 0x0040

	vFDAttributes = 0x00000004
	vFDWriteTime  = 0x00000020
	vFDFileSize   = 0x00000040
	vFDProgressUI = 0x00004000

	vFileAttributeNormal = 0x00000080
	vFileDescriptorSize  = 592
	vStatTyStream        = 2
	vStatFlagNoName      = 1
	vStreamSeekSet       = 0
	vStreamSeekCur       = 1

	vCOInitMultithreaded = 0x0
	vClsCtxInprocServer  = 0x1
)

type winGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type winFormatEtc struct {
	Format uint16
	Device uintptr
	Aspect uint32
	Index  int32
	Tymed  uint32
}

type winStgMedium struct {
	Tymed         uint32
	Handle        uintptr
	UnkForRelease uintptr
}

type winFileTime struct {
	LowDateTime  uint32
	HighDateTime uint32
}

type winStatStg struct {
	PwcsName          uintptr
	Type              uint32
	pad0              uint32
	CbSize            uint64
	Mtime             winFileTime
	Ctime             winFileTime
	Atime             winFileTime
	GrfMode           uint32
	GrfLocksSupported uint32
	Clsid             winGUID
	GrfStateBits      uint32
	Reserved          uint32
}

type winPoint struct{ X, Y int32 }

type winSHDragImage struct {
	Size   winPoint
	Offset winPoint
	Bitmap uintptr
	Key    uint32
}

type winBitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

var (
	vOle32    = syscall.NewLazyDLL("ole32.dll")
	vKernel32 = syscall.NewLazyDLL("kernel32.dll")
	vGdi32    = syscall.NewLazyDLL("gdi32.dll")

	procVCoInitializeEx                     = vOle32.NewProc("CoInitializeEx")
	procVCoCreateInstance                   = vOle32.NewProc("CoCreateInstance")
	procVCoMarshalInterThreadInterfaceInStr = vOle32.NewProc("CoMarshalInterThreadInterfaceInStream")
	procVCoGetInterfaceAndReleaseStream     = vOle32.NewProc("CoGetInterfaceAndReleaseStream")
	procVCoTaskMemAlloc                     = vOle32.NewProc("CoTaskMemAlloc")
	procVCoTaskMemFree                      = vOle32.NewProc("CoTaskMemFree")
	procVDoDragDrop                         = vOle32.NewProc("DoDragDrop")
	procVOleDuplicateData                   = vOle32.NewProc("OleDuplicateData")
	procVReleaseStgMedium                   = vOle32.NewProc("ReleaseStgMedium")

	procVRegisterClipboardFormatW = user32.NewProc("RegisterClipboardFormatW")
	procVReleaseCapture           = user32.NewProc("ReleaseCapture")

	procVGlobalAlloc  = vKernel32.NewProc("GlobalAlloc")
	procVGlobalLock   = vKernel32.NewProc("GlobalLock")
	procVGlobalUnlock = vKernel32.NewProc("GlobalUnlock")
	procVGlobalFree   = vKernel32.NewProc("GlobalFree")

	procVCreateDIBSection = vGdi32.NewProc("CreateDIBSection")
	procVDeleteObject     = vGdi32.NewProc("DeleteObject")

	vIIDUnknown          = parseWinGUID("00000000-0000-0000-c000-000000000046")
	vIIDDataObject       = parseWinGUID("0000010e-0000-0000-c000-000000000046")
	vIIDDropSource       = parseWinGUID("00000121-0000-0000-c000-000000000046")
	vIIDEnumFormatEtc    = parseWinGUID("00000103-0000-0000-c000-000000000046")
	vIIDSequentialStream = parseWinGUID("0c733a30-2a1c-11ce-ade5-00aa0044773d")
	vIIDStream           = parseWinGUID("0000000c-0000-0000-c000-000000000046")
	vIIDAsyncCapability  = parseWinGUID("3d8b0590-f691-11d2-8ea9-006097df5bd4")
	vIIDDragSourceHelper = parseWinGUID("de5bf786-477a-11d2-839d-00c04fd918d0")
	vCLSIDDragDropHelper = parseWinGUID("4657278a-411b-11d2-839a-00c04fd918d0")

	vComOnce        sync.Once
	vDataObjectVtbl [12]uintptr
	vAsyncCapVtbl   [8]uintptr
	vDropSourceVtbl [5]uintptr
	vFormatEnumVtbl [7]uintptr
	vStreamVtbl     [14]uintptr

	vCFFiledescW        uint16
	vCFFileContents     uint16
	vCFPreferredDropEff uint16

	vObjMu       sync.Mutex
	vDataObjects = map[uintptr]*virtualDataObject{}
	vAsyncViews  = map[uintptr]*virtualAsyncView{}
	vDropSources = map[uintptr]*virtualDropSource{}
	vFormatEnums = map[uintptr]*virtualFormatEnum{}
	vStreams     = map[uintptr]*virtualFileStream{}

	vMTAOnce sync.Once
	vMTACh   chan mtaStreamReq
)

type mtaStreamReq struct {
	batch  *app.DragStreamBatch
	index  int
	respCh chan mtaStreamResp
}

type mtaStreamResp struct {
	marshaled uintptr
	hr        uintptr
}

func virtualDragSupported() bool { return true }

func parseWinGUID(s string) winGUID {
	// Format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
	var g winGUID
	d1, _ := strconv.ParseUint(s[0:8], 16, 32)
	d2, _ := strconv.ParseUint(s[9:13], 16, 16)
	d3, _ := strconv.ParseUint(s[14:18], 16, 16)
	d4a, _ := strconv.ParseUint(s[19:23], 16, 16)
	d4b, _ := strconv.ParseUint(s[24:36], 16, 64)
	g.Data1 = uint32(d1)
	g.Data2 = uint16(d2)
	g.Data3 = uint16(d3)
	g.Data4[0] = byte(d4a >> 8)
	g.Data4[1] = byte(d4a)
	for i := range 6 {
		g.Data4[2+i] = byte(d4b >> (40 - 8*i))
	}
	return g
}

func vRegisterFormat(name string) uint16 {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	r, _, _ := procVRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p)))
	return uint16(r)
}

func vNativePtr(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

func vCOMCall(obj uintptr, method int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(vNativePtr(obj))
	fn := *(*uintptr)(vNativePtr(vtbl + uintptr(method)*unsafe.Sizeof(uintptr(0))))
	var a [8]uintptr
	a[0] = obj
	copy(a[1:], args)
	r, _, _ := syscall.SyscallN(fn, a[:len(args)+1]...)
	return r
}

func vCOMAddRef(obj uintptr) uintptr {
	if obj == 0 {
		return 0
	}
	return vCOMCall(obj, 1)
}

func vCOMRelease(obj uintptr) uintptr {
	if obj == 0 {
		return 0
	}
	return vCOMCall(obj, 2)
}

func vGlobalBytes(b []byte) uintptr {
	h, _, _ := procVGlobalAlloc.Call(vGmemMoveable|vGmemZeroInit, uintptr(max(len(b), 1)))
	if h == 0 {
		return 0
	}
	p, _, _ := procVGlobalLock.Call(h)
	if p == 0 {
		procVGlobalFree.Call(h)
		return 0
	}
	if len(b) > 0 {
		copy(unsafe.Slice((*byte)(vNativePtr(p)), len(b)), b)
	}
	procVGlobalUnlock.Call(h)
	return h
}

func unixToWinFileTime(sec int64, nsec int) winFileTime {
	// Windows FILETIME counts 100-ns intervals since 1601-01-01 UTC.
	const epochDiff = int64(11644473600)
	if sec < -epochDiff {
		return winFileTime{}
	}
	ticks := uint64(sec+epochDiff)*10_000_000 + uint64(nsec/100)
	return winFileTime{
		LowDateTime:  uint32(ticks),
		HighDateTime: uint32(ticks >> 32),
	}
}

func encodeFileGroupDescriptorW(entries []remote.Entry, names []string) []byte {
	buf := make([]byte, 4+len(entries)*vFileDescriptorSize)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(entries)))
	for i, e := range entries {
		off := 4 + i*vFileDescriptorSize
		flags := uint32(vFDAttributes | vFDProgressUI)
		if e.Size >= 0 {
			flags |= vFDFileSize
		}
		if !e.ModTime.IsZero() {
			flags |= vFDWriteTime
		}
		binary.LittleEndian.PutUint32(buf[off:off+4], flags)
		binary.LittleEndian.PutUint32(buf[off+36:off+40], vFileAttributeNormal)
		if !e.ModTime.IsZero() {
			ft := unixToWinFileTime(e.ModTime.Unix(), e.ModTime.Nanosecond())
			binary.LittleEndian.PutUint32(buf[off+56:off+60], ft.LowDateTime)
			binary.LittleEndian.PutUint32(buf[off+60:off+64], ft.HighDateTime)
		}
		if e.Size >= 0 {
			sz := uint64(e.Size)
			binary.LittleEndian.PutUint32(buf[off+64:off+68], uint32(sz>>32))
			binary.LittleEndian.PutUint32(buf[off+68:off+72], uint32(sz))
		}
		name := ""
		if i < len(names) {
			name = names[i]
		} else {
			name = e.Name
		}
		u16 := utf16.Encode([]rune(name))
		if len(u16) > 259 {
			u16 = u16[:259]
		}
		for j, ch := range u16 {
			pos := off + 72 + j*2
			binary.LittleEndian.PutUint16(buf[pos:pos+2], ch)
		}
	}
	return buf
}

// ---------------------------------------------------------------------------
// COM object definitions
// ---------------------------------------------------------------------------

type virtualDataObject struct {
	vtbl      *[12]uintptr
	refs      atomic.Int32
	self      uintptr
	asyncSelf uintptr
	asyncView *virtualAsyncView
	batch     *app.DragStreamBatch
	entries   []remote.Entry
	names     []string
	pinner    runtime.Pinner

	mu          sync.Mutex
	extra       map[uint16]winStgMedium
	extraOrder  []uint16
	asyncMode   bool
	inOperation bool
	failedErr   error
}

type virtualAsyncView struct {
	vtbl  *[8]uintptr
	owner *virtualDataObject
}

type virtualDropSource struct {
	vtbl     *[5]uintptr
	refs     atomic.Int32
	self     uintptr
	escaped  bool
	canceled bool
	pinner   runtime.Pinner
}

type virtualFormatEnum struct {
	vtbl    *[7]uintptr
	refs    atomic.Int32
	self    uintptr
	formats []winFormatEtc
	pos     int
	pinner  runtime.Pinner
}

type virtualFileStream struct {
	vtbl   *[14]uintptr
	refs   atomic.Int32
	self   uintptr
	batch  *app.DragStreamBatch
	index  int
	entry  remote.Entry
	name   string
	ctx    context.Context
	cancel context.CancelFunc
	pinner runtime.Pinner

	mu     sync.Mutex
	rc     io.ReadCloser
	offset int64
	eof    bool
	closed bool
}

func newVirtualDataObject(batch *app.DragStreamBatch) *virtualDataObject {
	initVirtualCOM()
	entries := batch.Entries()
	names := batch.LocalNames()
	d := &virtualDataObject{
		vtbl:      &vDataObjectVtbl,
		batch:     batch,
		entries:   entries,
		names:     names,
		extra:     make(map[uint16]winStgMedium),
		asyncMode: true,
	}
	av := &virtualAsyncView{
		vtbl:  &vAsyncCapVtbl,
		owner: d,
	}
	d.asyncView = av
	d.refs.Store(1)
	d.pinner.Pin(d)
	d.pinner.Pin(av)
	d.self = uintptr(unsafe.Pointer(d))
	d.asyncSelf = uintptr(unsafe.Pointer(av))
	vObjMu.Lock()
	vDataObjects[d.self] = d
	vAsyncViews[d.asyncSelf] = av
	vObjMu.Unlock()
	return d
}

func (d *virtualDataObject) addRef() uintptr {
	return uintptr(d.refs.Add(1))
}

func (d *virtualDataObject) release() uintptr {
	n := d.refs.Add(-1)
	if n == 0 {
		vObjMu.Lock()
		delete(vDataObjects, d.self)
		delete(vAsyncViews, d.asyncSelf)
		vObjMu.Unlock()
		d.mu.Lock()
		for _, m := range d.extra {
			procVReleaseStgMedium.Call(uintptr(unsafe.Pointer(&m)))
		}
		d.extra = nil
		d.extraOrder = nil
		d.mu.Unlock()
		d.pinner.Unpin()
	}
	return uintptr(n)
}

func newVirtualDropSource() *virtualDropSource {
	initVirtualCOM()
	s := &virtualDropSource{vtbl: &vDropSourceVtbl}
	s.refs.Store(1)
	s.pinner.Pin(s)
	s.self = uintptr(unsafe.Pointer(s))
	vObjMu.Lock()
	vDropSources[s.self] = s
	vObjMu.Unlock()
	return s
}

func newVirtualFormatEnum(formats []winFormatEtc, pos int) uintptr {
	e := &virtualFormatEnum{
		vtbl:    &vFormatEnumVtbl,
		formats: slices.Clone(formats),
		pos:     pos,
	}
	e.refs.Store(1)
	e.pinner.Pin(e)
	e.self = uintptr(unsafe.Pointer(e))
	vObjMu.Lock()
	vFormatEnums[e.self] = e
	vObjMu.Unlock()
	return e.self
}

func newVirtualFileStream(batch *app.DragStreamBatch, index int) *virtualFileStream {
	entries := batch.Entries()
	names := batch.LocalNames()
	ctx, cancel := context.WithCancel(context.Background())
	s := &virtualFileStream{
		vtbl:   &vStreamVtbl,
		batch:  batch,
		index:  index,
		entry:  entries[index],
		name:   names[index],
		ctx:    ctx,
		cancel: cancel,
	}
	s.refs.Store(1)
	s.pinner.Pin(s)
	s.self = uintptr(unsafe.Pointer(s))
	vObjMu.Lock()
	vStreams[s.self] = s
	vObjMu.Unlock()
	return s
}

func (s *virtualFileStream) addRef() uintptr {
	return uintptr(s.refs.Add(1))
}

func (s *virtualFileStream) release() uintptr {
	n := s.refs.Add(-1)
	if n == 0 {
		vObjMu.Lock()
		delete(vStreams, s.self)
		vObjMu.Unlock()
		s.cancel()
		s.mu.Lock()
		s.closed = true
		rc := s.rc
		s.rc = nil
		s.mu.Unlock()
		if rc != nil {
			_ = rc.Close()
		}
		s.pinner.Unpin()
	}
	return uintptr(n)
}

func (d *virtualDataObject) offeredFormats() []winFormatEtc {
	out := []winFormatEtc{
		{Format: vCFFiledescW, Aspect: vAspectContent, Index: -1, Tymed: vTymedHGlobal},
		{Format: vCFFileContents, Aspect: vAspectContent, Index: -1, Tymed: vTymedStream},
		{Format: vCFPreferredDropEff, Aspect: vAspectContent, Index: -1, Tymed: vTymedHGlobal},
	}
	d.mu.Lock()
	for _, f := range d.extraOrder {
		out = append(out, winFormatEtc{Format: f, Aspect: vAspectContent, Index: -1, Tymed: vTymedHGlobal})
	}
	d.mu.Unlock()
	return out
}

func (d *virtualDataObject) acceptsFormat(f winFormatEtc) bool {
	if f.Aspect != vAspectContent {
		return false
	}
	switch f.Format {
	case vCFFiledescW, vCFPreferredDropEff:
		return f.Index == -1 && f.Tymed&vTymedHGlobal != 0
	case vCFFileContents:
		return (f.Index == -1 || (f.Index >= 0 && int(f.Index) < len(d.entries))) && f.Tymed&vTymedStream != 0
	default:
		if f.Index != -1 || f.Tymed&vTymedHGlobal == 0 {
			return false
		}
		d.mu.Lock()
		_, ok := d.extra[f.Format]
		d.mu.Unlock()
		return ok
	}
}

func ensureMTAWorker() {
	vMTAOnce.Do(func() {
		vMTACh = make(chan mtaStreamReq, 8)
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			_, _, _ = procVCoInitializeEx.Call(0, vCOInitMultithreaded)
			close(ready)
			for req := range vMTACh {
				st := newVirtualFileStream(req.batch, req.index)
				var marshaled uintptr
				hr, _, _ := procVCoMarshalInterThreadInterfaceInStr.Call(
					uintptr(unsafe.Pointer(&vIIDStream)),
					st.self,
					uintptr(unsafe.Pointer(&marshaled)),
				)
				// Transfer ownership to the marshaled stream (or destroy on error).
				st.release()
				req.respCh <- mtaStreamResp{marshaled: marshaled, hr: hr}
			}
		}()
		<-ready
	})
}

// requestMTAStream creates a virtualFileStream inside the singleton MTA
// apartment and returns an unmarshaled IStream proxy usable from the calling
// thread without blocking the STA UI thread on remote reads.
func requestMTAStream(batch *app.DragStreamBatch, index int) (uintptr, uintptr) {
	ensureMTAWorker()
	respCh := make(chan mtaStreamResp, 1)
	vMTACh <- mtaStreamReq{batch: batch, index: index, respCh: respCh}
	resp := <-respCh
	if int32(resp.hr) < 0 || resp.marshaled == 0 {
		if int32(resp.hr) >= 0 {
			return 0, vEFail
		}
		return 0, resp.hr
	}
	var proxy uintptr
	hr, _, _ := procVCoGetInterfaceAndReleaseStream.Call(
		resp.marshaled,
		uintptr(unsafe.Pointer(&vIIDStream)),
		uintptr(unsafe.Pointer(&proxy)),
	)
	if int32(hr) < 0 || proxy == 0 {
		if int32(hr) >= 0 {
			return 0, vEFail
		}
		return 0, hr
	}
	return proxy, vSOK
}

func vDataObjectLookup(this uintptr) *virtualDataObject {
	vObjMu.Lock()
	d := vDataObjects[this]
	vObjMu.Unlock()
	return d
}

func vAsyncViewLookup(this uintptr) *virtualAsyncView {
	vObjMu.Lock()
	a := vAsyncViews[this]
	vObjMu.Unlock()
	return a
}

func vDropSourceLookup(this uintptr) *virtualDropSource {
	vObjMu.Lock()
	s := vDropSources[this]
	vObjMu.Unlock()
	return s
}

func vFormatEnumLookup(this uintptr) *virtualFormatEnum {
	vObjMu.Lock()
	e := vFormatEnums[this]
	vObjMu.Unlock()
	return e
}

func vStreamLookup(this uintptr) *virtualFileStream {
	vObjMu.Lock()
	s := vStreams[this]
	vObjMu.Unlock()
	return s
}

func vDataObjectQI(d *virtualDataObject, riid, out uintptr) uintptr {
	*(*uintptr)(vNativePtr(out)) = 0
	iid := *(*winGUID)(vNativePtr(riid))
	switch iid {
	case vIIDUnknown, vIIDDataObject:
		*(*uintptr)(vNativePtr(out)) = d.self
		d.addRef()
		return vSOK
	case vIIDAsyncCapability:
		*(*uintptr)(vNativePtr(out)) = d.asyncSelf
		d.addRef()
		return vSOK
	default:
		return vENoInterface
	}
}

func initVirtualCOM() {
	vComOnce.Do(func() {
		vCFFiledescW = vRegisterFormat("FileGroupDescriptorW")
		vCFFileContents = vRegisterFormat("FileContents")
		vCFPreferredDropEff = vRegisterFormat("Preferred DropEffect")

		notImpl3 := syscall.NewCallback(func(this, a, b uintptr) uintptr { return vENotImpl })
		notImpl4 := syscall.NewCallback(func(this, a, b, c uintptr) uintptr { return vENotImpl })
		notImpl5 := syscall.NewCallback(func(this, a, b, c, d uintptr) uintptr { return vENotImpl })

		vDataObjectVtbl = [12]uintptr{
			// QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				d := vDataObjectLookup(this)
				if d == nil {
					return vEFail
				}
				return vDataObjectQI(d, riid, out)
			}),
			// AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				if d := vDataObjectLookup(this); d != nil {
					return d.addRef()
				}
				return 0
			}),
			// Release
			syscall.NewCallback(func(this uintptr) uintptr {
				if d := vDataObjectLookup(this); d != nil {
					return d.release()
				}
				return 0
			}),
			// GetData
			syscall.NewCallback(func(this, pformat, pmedium uintptr) uintptr {
				d := vDataObjectLookup(this)
				if d == nil {
					return vEFail
				}
				f := *(*winFormatEtc)(vNativePtr(pformat))
				med := (*winStgMedium)(vNativePtr(pmedium))
				*med = winStgMedium{}
				if f.Aspect != vAspectContent {
					return vDVFormatEtc
				}
				switch f.Format {
				case vCFFiledescW:
					if f.Index != -1 || f.Tymed&vTymedHGlobal == 0 {
						return vDVFormatEtc
					}
					h := vGlobalBytes(encodeFileGroupDescriptorW(d.entries, d.names))
					if h == 0 {
						return vEOutOfMemory
					}
					*med = winStgMedium{Tymed: vTymedHGlobal, Handle: h}
					return vSOK
				case vCFPreferredDropEff:
					if f.Index != -1 || f.Tymed&vTymedHGlobal == 0 {
						return vDVFormatEtc
					}
					var b [4]byte
					binary.LittleEndian.PutUint32(b[:], vDropEffectCop)
					h := vGlobalBytes(b[:])
					if h == 0 {
						return vEOutOfMemory
					}
					*med = winStgMedium{Tymed: vTymedHGlobal, Handle: h}
					return vSOK
				case vCFFileContents:
					if f.Tymed&vTymedStream == 0 {
						return vDVFormatEtc
					}
					idx := int(f.Index)
					if f.Index == -1 {
						idx = 0
					}
					if idx < 0 || idx >= len(d.entries) {
						return vDVFormatEtc
					}
					proxy, hr := requestMTAStream(d.batch, idx)
					if int32(hr) < 0 {
						d.mu.Lock()
						if d.failedErr == nil {
							d.failedErr = fmt.Errorf("无法创建虚拟文件流 (HRESULT 0x%08x)", uint32(hr))
						}
						d.mu.Unlock()
						return hr
					}
					*med = winStgMedium{Tymed: vTymedStream, Handle: proxy}
					return vSOK
				default:
					if f.Index != -1 || f.Tymed&vTymedHGlobal == 0 {
						return vDVFormatEtc
					}
					d.mu.Lock()
					stored, ok := d.extra[f.Format]
					d.mu.Unlock()
					if !ok || stored.Handle == 0 {
						return vDVFormatEtc
					}
					h, _, _ := procVOleDuplicateData.Call(stored.Handle, uintptr(f.Format), 0)
					if h == 0 {
						return vEFail
					}
					*med = winStgMedium{Tymed: vTymedHGlobal, Handle: h}
					return vSOK
				}
			}),
			// GetDataHere
			notImpl3,
			// QueryGetData
			syscall.NewCallback(func(this, pformat uintptr) uintptr {
				d := vDataObjectLookup(this)
				if d == nil {
					return vEFail
				}
				f := *(*winFormatEtc)(vNativePtr(pformat))
				if d.acceptsFormat(f) {
					return vSOK
				}
				return vDVFormatEtc
			}),
			// GetCanonicalFormatEtc
			syscall.NewCallback(func(this, in, out uintptr) uintptr {
				*(*winFormatEtc)(vNativePtr(out)) = *(*winFormatEtc)(vNativePtr(in))
				(*winFormatEtc)(vNativePtr(out)).Device = 0
				return vDataSSameFormatEtc
			}),
			// SetData
			syscall.NewCallback(func(this, pformat, pmedium, fRelease uintptr) uintptr {
				d := vDataObjectLookup(this)
				if d == nil {
					return vEFail
				}
				f := *(*winFormatEtc)(vNativePtr(pformat))
				m := *(*winStgMedium)(vNativePtr(pmedium))
				if f.Aspect != vAspectContent || f.Index != -1 || m.Tymed != vTymedHGlobal {
					return vDVFormatEtc
				}
				if fRelease == 0 {
					h, _, _ := procVOleDuplicateData.Call(m.Handle, uintptr(f.Format), 0)
					if h == 0 {
						return vEFail
					}
					m = winStgMedium{Tymed: vTymedHGlobal, Handle: h}
				}
				d.mu.Lock()
				if old, ok := d.extra[f.Format]; ok {
					procVReleaseStgMedium.Call(uintptr(unsafe.Pointer(&old)))
				} else {
					d.extraOrder = append(d.extraOrder, f.Format)
				}
				d.extra[f.Format] = m
				d.mu.Unlock()
				return vSOK
			}),
			// EnumFormatEtc
			syscall.NewCallback(func(this, direction, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				if direction != 1 {
					return vENotImpl
				}
				d := vDataObjectLookup(this)
				if d == nil {
					return vEFail
				}
				*(*uintptr)(vNativePtr(out)) = newVirtualFormatEnum(d.offeredFormats(), 0)
				return vSOK
			}),
			// DAdvise
			syscall.NewCallback(func(this, a, b, c, d uintptr) uintptr { return vOLEEAdviseNotSupp }),
			// DUnadvise
			syscall.NewCallback(func(this, a uintptr) uintptr { return vOLEEAdviseNotSupp }),
			// EnumDAdvise
			syscall.NewCallback(func(this, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				return vOLEEAdviseNotSupp
			}),
		}

		vAsyncCapVtbl = [8]uintptr{
			// QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				return vDataObjectQI(a.owner, riid, out)
			}),
			// AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				if a := vAsyncViewLookup(this); a != nil && a.owner != nil {
					return a.owner.addRef()
				}
				return 0
			}),
			// Release
			syscall.NewCallback(func(this uintptr) uintptr {
				if a := vAsyncViewLookup(this); a != nil && a.owner != nil {
					return a.owner.release()
				}
				return 0
			}),
			// SetAsyncMode
			syscall.NewCallback(func(this, fDoOpAsync uintptr) uintptr {
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				a.owner.mu.Lock()
				a.owner.asyncMode = fDoOpAsync != 0
				a.owner.mu.Unlock()
				return vSOK
			}),
			// GetAsyncMode
			syscall.NewCallback(func(this, pfIsOpAsync uintptr) uintptr {
				if pfIsOpAsync == 0 {
					return vEInvalidArg
				}
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				a.owner.mu.Lock()
				on := a.owner.asyncMode
				a.owner.mu.Unlock()
				if on {
					*(*int32)(vNativePtr(pfIsOpAsync)) = 1
				} else {
					*(*int32)(vNativePtr(pfIsOpAsync)) = 0
				}
				return vSOK
			}),
			// StartOperation
			syscall.NewCallback(func(this, pbc uintptr) uintptr {
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				a.owner.mu.Lock()
				a.owner.inOperation = true
				a.owner.mu.Unlock()
				return vSOK
			}),
			// InOperation
			syscall.NewCallback(func(this, pfInAsyncOp uintptr) uintptr {
				if pfInAsyncOp == 0 {
					return vEInvalidArg
				}
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				a.owner.mu.Lock()
				in := a.owner.inOperation
				a.owner.mu.Unlock()
				if in {
					*(*int32)(vNativePtr(pfInAsyncOp)) = 1
				} else {
					*(*int32)(vNativePtr(pfInAsyncOp)) = 0
				}
				return vSOK
			}),
			// EndOperation
			syscall.NewCallback(func(this, hResult, pbc, dwEffects uintptr) uintptr {
				a := vAsyncViewLookup(this)
				if a == nil || a.owner == nil {
					return vEFail
				}
				a.owner.mu.Lock()
				a.owner.inOperation = false
				a.owner.mu.Unlock()
				return vSOK
			}),
		}

		vDropSourceVtbl = [5]uintptr{
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				iid := *(*winGUID)(vNativePtr(riid))
				if iid != vIIDUnknown && iid != vIIDDropSource {
					return vENoInterface
				}
				*(*uintptr)(vNativePtr(out)) = this
				if s := vDropSourceLookup(this); s != nil {
					s.refs.Add(1)
				}
				return vSOK
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				if s := vDropSourceLookup(this); s != nil {
					return uintptr(s.refs.Add(1))
				}
				return 0
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				s := vDropSourceLookup(this)
				if s == nil {
					return 0
				}
				n := s.refs.Add(-1)
				if n == 0 {
					vObjMu.Lock()
					delete(vDropSources, s.self)
					vObjMu.Unlock()
					s.pinner.Unpin()
				}
				return uintptr(n)
			}),
			syscall.NewCallback(func(this, escape, keys uintptr) uintptr {
				s := vDropSourceLookup(this)
				if escape != 0 || (s != nil && s.canceled) {
					if s != nil {
						s.escaped = true
					}
					return vDragDropCancel
				}
				if keys&1 == 0 {
					return vDragDropDrop
				}
				return vSOK
			}),
			syscall.NewCallback(func(this, effect uintptr) uintptr {
				return vDragDefaultCursors
			}),
		}

		vFormatEnumVtbl = [7]uintptr{
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				iid := *(*winGUID)(vNativePtr(riid))
				if iid != vIIDUnknown && iid != vIIDEnumFormatEtc {
					return vENoInterface
				}
				*(*uintptr)(vNativePtr(out)) = this
				if e := vFormatEnumLookup(this); e != nil {
					e.refs.Add(1)
				}
				return vSOK
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				if e := vFormatEnumLookup(this); e != nil {
					return uintptr(e.refs.Add(1))
				}
				return 0
			}),
			syscall.NewCallback(func(this uintptr) uintptr {
				e := vFormatEnumLookup(this)
				if e == nil {
					return 0
				}
				n := e.refs.Add(-1)
				if n == 0 {
					vObjMu.Lock()
					delete(vFormatEnums, e.self)
					vObjMu.Unlock()
					e.pinner.Unpin()
				}
				return uintptr(n)
			}),
			// Next
			syscall.NewCallback(func(this, count, out, fetched uintptr) uintptr {
				e := vFormatEnumLookup(this)
				if e == nil {
					return vEFail
				}
				n := min(int(count), len(e.formats)-e.pos)
				if n > 0 {
					copy(unsafe.Slice((*winFormatEtc)(vNativePtr(out)), n), e.formats[e.pos:e.pos+n])
					e.pos += n
				}
				if fetched != 0 {
					*(*uint32)(vNativePtr(fetched)) = uint32(n)
				}
				if n < int(count) {
					return vSFalse
				}
				return vSOK
			}),
			// Skip
			syscall.NewCallback(func(this, count uintptr) uintptr {
				e := vFormatEnumLookup(this)
				if e == nil {
					return vEFail
				}
				n := min(int(count), len(e.formats)-e.pos)
				e.pos += n
				if n < int(count) {
					return vSFalse
				}
				return vSOK
			}),
			// Reset
			syscall.NewCallback(func(this uintptr) uintptr {
				if e := vFormatEnumLookup(this); e != nil {
					e.pos = 0
				}
				return vSOK
			}),
			// Clone
			syscall.NewCallback(func(this, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				e := vFormatEnumLookup(this)
				if e == nil {
					return vEFail
				}
				*(*uintptr)(vNativePtr(out)) = newVirtualFormatEnum(e.formats, e.pos)
				return vSOK
			}),
		}

		vStreamVtbl = [14]uintptr{
			// QueryInterface
			syscall.NewCallback(func(this, riid, out uintptr) uintptr {
				*(*uintptr)(vNativePtr(out)) = 0
				iid := *(*winGUID)(vNativePtr(riid))
				if iid != vIIDUnknown && iid != vIIDSequentialStream && iid != vIIDStream {
					return vENoInterface
				}
				*(*uintptr)(vNativePtr(out)) = this
				if s := vStreamLookup(this); s != nil {
					s.addRef()
				}
				return vSOK
			}),
			// AddRef
			syscall.NewCallback(func(this uintptr) uintptr {
				if s := vStreamLookup(this); s != nil {
					return s.addRef()
				}
				return 0
			}),
			// Release
			syscall.NewCallback(func(this uintptr) uintptr {
				if s := vStreamLookup(this); s != nil {
					return s.release()
				}
				return 0
			}),
			// Read(pv, cb, pcbRead)
			syscall.NewCallback(func(this, pv, cb, pcbRead uintptr) uintptr {
				s := vStreamLookup(this)
				if s == nil {
					return vEFail
				}
				want := int(uint32(cb))
				if pcbRead != 0 {
					*(*uint32)(vNativePtr(pcbRead)) = 0
				}
				if want == 0 {
					return vSOK
				}
				s.mu.Lock()
				if s.closed {
					s.mu.Unlock()
					return vEAbort
				}
				if s.eof {
					s.mu.Unlock()
					return vSFalse
				}
				rc := s.rc
				s.mu.Unlock()
				if rc == nil {
					opened, err := s.batch.OpenFile(s.ctx, s.index)
					if err != nil {
						if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
							return vEAbort
						}
						s.batch.ReportError(s.index, err)
						return vStgEReadFault
					}
					s.mu.Lock()
					if s.closed {
						s.mu.Unlock()
						_ = opened.Close()
						return vEAbort
					}
					s.rc = opened
					rc = opened
					s.mu.Unlock()
				}
				dst := unsafe.Slice((*byte)(vNativePtr(pv)), want)
				total := 0
				for total < want {
					n, err := rc.Read(dst[total:])
					if n > 0 {
						total += n
						s.mu.Lock()
						s.offset += int64(n)
						s.mu.Unlock()
					}
					if err != nil {
						if err == io.EOF {
							s.mu.Lock()
							s.eof = true
							s.mu.Unlock()
							break
						}
						if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
							return vEAbort
						}
						s.batch.ReportError(s.index, err)
						return vStgEReadFault
					}
					if n == 0 {
						break
					}
				}
				if pcbRead != 0 {
					*(*uint32)(vNativePtr(pcbRead)) = uint32(total)
				}
				if total < want {
					return vSFalse
				}
				return vSOK
			}),
			// Write
			notImpl4,
			// Seek(dlibMove, dwOrigin, plibNewPosition)
			syscall.NewCallback(func(this, move, origin, newPos uintptr) uintptr {
				s := vStreamLookup(this)
				if s == nil {
					return vEFail
				}
				s.mu.Lock()
				cur := s.offset
				s.mu.Unlock()
				delta := int64(move)
				switch uint32(origin) {
				case vStreamSeekCur:
					if delta != 0 {
						return vStgEInvalidFunction
					}
					if newPos != 0 {
						*(*uint64)(vNativePtr(newPos)) = uint64(cur)
					}
					return vSOK
				case vStreamSeekSet:
					if delta != cur {
						return vStgEInvalidFunction
					}
					if newPos != 0 {
						*(*uint64)(vNativePtr(newPos)) = uint64(cur)
					}
					return vSOK
				default:
					return vStgEInvalidFunction
				}
			}),
			// SetSize
			syscall.NewCallback(func(this, a uintptr) uintptr { return vENotImpl }),
			// CopyTo
			notImpl5,
			// Commit
			syscall.NewCallback(func(this, a uintptr) uintptr { return vSOK }),
			// Revert
			syscall.NewCallback(func(this uintptr) uintptr { return vENotImpl }),
			// LockRegion
			notImpl4,
			// UnlockRegion
			notImpl4,
			// Stat(pstatstg, grfStatFlag)
			syscall.NewCallback(func(this, pstat, flags uintptr) uintptr {
				s := vStreamLookup(this)
				if s == nil || pstat == 0 {
					return vEInvalidArg
				}
				st := (*winStatStg)(vNativePtr(pstat))
				*st = winStatStg{}
				st.Type = vStatTyStream
				if s.entry.Size >= 0 {
					st.CbSize = uint64(s.entry.Size)
				}
				if !s.entry.ModTime.IsZero() {
					st.Mtime = unixToWinFileTime(s.entry.ModTime.Unix(), s.entry.ModTime.Nanosecond())
				}
				if uint32(flags)&vStatFlagNoName == 0 && s.name != "" {
					u16 := utf16.Encode([]rune(s.name))
					bytesLen := uintptr((len(u16) + 1) * 2)
					mem, _, _ := procVCoTaskMemAlloc.Call(bytesLen)
					if mem != 0 {
						dst := unsafe.Slice((*uint16)(vNativePtr(mem)), len(u16)+1)
						copy(dst, u16)
						dst[len(u16)] = 0
						st.PwcsName = mem
					}
				}
				return vSOK
			}),
			// Clone
			syscall.NewCallback(func(this, out uintptr) uintptr {
				if out != 0 {
					*(*uintptr)(vNativePtr(out)) = 0
				}
				return vENotImpl
			}),
		}
	})
}

// ---------------------------------------------------------------------------
// Drag preview bitmap & entry point
// ---------------------------------------------------------------------------

var tinyDigits = [11][5]byte{
	// 0..9 and '+' (index 10), 3px wide × 5px tall
	{0b111, 0b101, 0b101, 0b101, 0b111}, // 0
	{0b010, 0b110, 0b010, 0b010, 0b111}, // 1
	{0b111, 0b001, 0b111, 0b100, 0b111}, // 2
	{0b111, 0b001, 0b111, 0b001, 0b111}, // 3
	{0b101, 0b101, 0b111, 0b001, 0b001}, // 4
	{0b111, 0b100, 0b111, 0b001, 0b111}, // 5
	{0b111, 0b100, 0b111, 0b101, 0b111}, // 6
	{0b111, 0b001, 0b001, 0b001, 0b001}, // 7
	{0b111, 0b101, 0b111, 0b101, 0b111}, // 8
	{0b111, 0b101, 0b111, 0b001, 0b111}, // 9
	{0b000, 0b010, 0b111, 0b010, 0b000}, // +
}

// renderDragPreviewImage builds a clean 56×56 translucent file-card preview
// image with an optional count badge for multi-file drags.
func renderDragPreviewImage(count int) *image.RGBA {
	const size = 56
	img := image.NewRGBA(image.Rect(0, 0, size, size))

	set := func(x, y int, c color.NRGBA) {
		if x < 0 || y < 0 || x >= size || y >= size {
			return
		}
		img.Set(x, y, c)
	}
	fillRounded := func(x0, y0, w, h, r int, c color.NRGBA) {
		for y := y0; y < y0+h; y++ {
			for x := x0; x < x0+w; x++ {
				dx, dy := 0, 0
				if x < x0+r {
					dx = x0 + r - x
				} else if x >= x0+w-r {
					dx = x - (x0 + w - r - 1)
				}
				if y < y0+r {
					dy = y0 + r - y
				} else if y >= y0+h-r {
					dy = y - (y0 + h - r - 1)
				}
				if dx*dx+dy*dy <= r*r {
					set(x, y, c)
				}
			}
		}
	}
	strokeRect := func(x0, y0, w, h int, c color.NRGBA) {
		for x := x0; x < x0+w; x++ {
			set(x, y0, c)
			set(x, y0+h-1, c)
		}
		for y := y0; y < y0+h; y++ {
			set(x0, y, c)
			set(x0+w-1, y, c)
		}
	}

	// Stacked back card when dragging multiple files.
	if count > 1 {
		fillRounded(14, 4, 30, 38, 4, color.NRGBA{R: 226, G: 232, B: 240, A: 225})
		strokeRect(14, 4, 30, 38, color.NRGBA{R: 148, G: 163, B: 184, A: 220})
	}
	// Primary document card.
	fillRounded(10, 9, 30, 38, 4, color.NRGBA{R: 255, G: 255, B: 255, A: 245})
	strokeRect(10, 9, 30, 38, color.NRGBA{R: 100, G: 116, B: 139, A: 230})
	// Accent fold strip & document lines.
	fillRounded(15, 16, 12, 3, 1, color.NRGBA{R: 37, G: 99, B: 235, A: 220})
	fillRounded(15, 24, 20, 2, 1, color.NRGBA{R: 148, G: 163, B: 184, A: 220})
	fillRounded(15, 30, 20, 2, 1, color.NRGBA{R: 148, G: 163, B: 184, A: 220})
	fillRounded(15, 36, 14, 2, 1, color.NRGBA{R: 148, G: 163, B: 184, A: 220})

	// Count badge for multi-file drags.
	if count > 1 {
		label := strconv.Itoa(count)
		if count > 99 {
			label = "99+"
		}
		textW := len(label)*4 - 1
		bw := max(textW+8, 18)
		bh := 15
		bx := size - bw - 2
		by := size - bh - 4
		fillRounded(bx, by, bw, bh, 7, color.NRGBA{R: 37, G: 99, B: 235, A: 255})
		tx := bx + (bw-textW)/2
		ty := by + (bh-5)/2
		for i, ch := range label {
			idx := int(ch - '0')
			if ch == '+' {
				idx = 10
			}
			if idx < 0 || idx >= len(tinyDigits) {
				continue
			}
			glyph := tinyDigits[idx]
			for gy := range 5 {
				for gx := range 3 {
					if glyph[gy]&(1<<(2-gx)) != 0 {
						set(tx+i*4+gx, ty+gy, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
					}
				}
			}
		}
	}
	return img
}

func attachVirtualDragImage(dataObj uintptr, count int) {
	var helper uintptr
	hr, _, _ := procVCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&vCLSIDDragDropHelper)),
		0,
		vClsCtxInprocServer,
		uintptr(unsafe.Pointer(&vIIDDragSourceHelper)),
		uintptr(unsafe.Pointer(&helper)),
	)
	if int32(hr) < 0 || helper == 0 {
		return
	}
	defer vCOMRelease(helper)
	img := renderDragPreviewImage(count)
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	bi := winBitmapInfoHeader{
		Width:    int32(w),
		Height:   -int32(h),
		Planes:   1,
		BitCount: 32,
	}
	bi.Size = uint32(unsafe.Sizeof(bi))
	var bits uintptr
	bmp, _, _ := procVCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == 0 {
		if bmp != 0 {
			procVDeleteObject.Call(bmp)
		}
		return
	}
	defer procVDeleteObject.Call(bmp)
	pix := unsafe.Slice((*byte)(vNativePtr(bits)), w*h*4)
	for y := range h {
		for x := range w {
			si := y*img.Stride + x*4
			di := (y*w + x) * 4
			// DIB expects premultiplied BGRA.
			a := uint32(img.Pix[si+3])
			pix[di+0] = byte((uint32(img.Pix[si+2]) * a) / 255)
			pix[di+1] = byte((uint32(img.Pix[si+1]) * a) / 255)
			pix[di+2] = byte((uint32(img.Pix[si+0]) * a) / 255)
			pix[di+3] = byte(a)
		}
	}
	di := winSHDragImage{
		Size:   winPoint{X: int32(w), Y: int32(h)},
		Offset: winPoint{X: int32(w / 2), Y: int32(h / 2)},
		Bitmap: bmp,
		Key:    0xFFFFFFFF,
	}
	// IDragSourceHelper::InitializeFromBitmap (slot 3)
	vCOMCall(helper, 3, uintptr(unsafe.Pointer(&di)), dataObj)
}

func startNativeVirtualFileDrag(batch *app.DragStreamBatch, done func(error)) {
	if batch == nil {
		if done != nil {
			done(nil)
		}
		return
	}
	if !leftMouseButtonHeld() {
		if done != nil {
			done(nil)
		}
		return
	}
	dataObj := newVirtualDataObject(batch)
	source := newVirtualDropSource()
	defer func() {
		vCOMRelease(source.self)
		vCOMRelease(dataObj.self)
	}()
	attachVirtualDragImage(dataObj.self, len(dataObj.entries))
	procVReleaseCapture.Call()
	var effect uint32
	hr, _, _ := procVDoDragDrop.Call(dataObj.self, source.self, vDropEffectCop, uintptr(unsafe.Pointer(&effect)))
	var err error
	if int32(hr) < 0 {
		err = fmt.Errorf("DoDragDrop 失败 (HRESULT 0x%08x)", uint32(hr))
	} else {
		dataObj.mu.Lock()
		err = dataObj.failedErr
		dataObj.mu.Unlock()
	}
	if done != nil {
		done(err)
	}
}
