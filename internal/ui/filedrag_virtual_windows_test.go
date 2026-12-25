//go:build windows && (amd64 || arm64)

package ui

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

func TestVirtualDragWin32StructLayoutsAndDescriptorEncoding(t *testing.T) {
	if got := unsafe.Sizeof(winFormatEtc{}); got != 32 {
		t.Fatalf("sizeof(FORMATETC) = %d, want 32", got)
	}
	if got := unsafe.Sizeof(winStgMedium{}); got != 24 {
		t.Fatalf("sizeof(STGMEDIUM) = %d, want 24", got)
	}
	if got := unsafe.Sizeof(winStatStg{}); got != 80 {
		t.Fatalf("sizeof(STATSTG) = %d, want 80", got)
	}
	if got := unsafe.Offsetof(winStatStg{}.CbSize); got != 16 {
		t.Fatalf("offsetof(STATSTG.cbSize) = %d, want 16", got)
	}

	mod := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	entries := []remote.Entry{
		{Name: "alpha.txt", Size: 12345, ModTime: mod},
		{Name: "huge.bin", Size: (2 << 32) + 99, ModTime: time.Time{}},
	}
	names := []string{"alpha.txt", "huge (2).bin"}
	buf := encodeFileGroupDescriptorW(entries, names)
	if len(buf) != 4+2*vFileDescriptorSize {
		t.Fatalf("FILEGROUPDESCRIPTORW len = %d, want %d", len(buf), 4+2*vFileDescriptorSize)
	}
	if got := binary.LittleEndian.Uint32(buf[0:4]); got != 2 {
		t.Fatalf("cItems = %d, want 2", got)
	}

	// Entry 0 checks
	off0 := 4
	flags0 := binary.LittleEndian.Uint32(buf[off0 : off0+4])
	if flags0&(vFDAttributes|vFDProgressUI|vFDFileSize|vFDWriteTime) != (vFDAttributes | vFDProgressUI | vFDFileSize | vFDWriteTime) {
		t.Errorf("entry 0 flags = %#x", flags0)
	}
	sz0 := (uint64(binary.LittleEndian.Uint32(buf[off0+64:off0+68])) << 32) | uint64(binary.LittleEndian.Uint32(buf[off0+68:off0+72]))
	if sz0 != 12345 {
		t.Errorf("entry 0 size = %d, want 12345", sz0)
	}
	var name0 []uint16
	for i := range 260 {
		ch := binary.LittleEndian.Uint16(buf[off0+72+i*2 : off0+74+i*2])
		if ch == 0 {
			break
		}
		name0 = append(name0, ch)
	}
	if got := string(utf16.Decode(name0)); got != "alpha.txt" {
		t.Errorf("entry 0 name = %q, want alpha.txt", got)
	}

	// Entry 1 checks (>4 GiB split high/low, no write time)
	off1 := 4 + vFileDescriptorSize
	flags1 := binary.LittleEndian.Uint32(buf[off1 : off1+4])
	if flags1&vFDWriteTime != 0 {
		t.Errorf("entry 1 zero ModTime should not set FD_WRITESTIME: %#x", flags1)
	}
	sz1 := (uint64(binary.LittleEndian.Uint32(buf[off1+64:off1+68])) << 32) | uint64(binary.LittleEndian.Uint32(buf[off1+68:off1+72]))
	if sz1 != uint64((2<<32)+99) {
		t.Errorf("entry 1 >4GiB size = %d, want %d", sz1, uint64((2<<32)+99))
	}
}

func TestVirtualDataObjectCrossApartmentStreamingAndCleanup(t *testing.T) {
	fs := shellTestNewFS()
	payloadA := bytes.Repeat([]byte("virtual-file-A-content-"), 9000) // ~207 KiB
	payloadB := []byte("small-B-payload")
	fs.addFile("/home/u/alpha.bin", payloadA)
	fs.addFile("/home/u/beta.txt", payloadB)
	h := shellTestMount(t, fs, config.Default(), 1000, 700)
	h.connect("h.example", "u", 22)

	var entries []remote.Entry
	for _, e := range h.a.Entries.Peek() {
		if e.Name == "alpha.bin" || e.Name == "beta.txt" {
			entries = append(entries, e)
		}
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 fixture entries, got %d", len(entries))
	}
	batch, err := h.a.PrepareDragStream(entries)
	if err != nil {
		t.Fatalf("PrepareDragStream: %v", err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	procVCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED

	d := newVirtualDataObject(batch)

	// QueryInterface for IDataObjectAsyncCapability and verify COM identity rule.
	var asyncPtr uintptr
	if hr := vCOMCall(d.self, 0, uintptr(unsafe.Pointer(&vIIDAsyncCapability)), uintptr(unsafe.Pointer(&asyncPtr))); hr != vSOK || asyncPtr == 0 {
		t.Fatalf("QI(IDataObjectAsyncCapability) hr=%#x ptr=%#x", hr, asyncPtr)
	}
	var unkBack uintptr
	if hr := vCOMCall(asyncPtr, 0, uintptr(unsafe.Pointer(&vIIDUnknown)), uintptr(unsafe.Pointer(&unkBack))); hr != vSOK || unkBack != d.self {
		t.Fatalf("asyncView QI(IUnknown) identity mismatch: hr=%#x got=%#x want=%#x", hr, unkBack, d.self)
	}
	vCOMRelease(unkBack)

	// AsyncCapability lifecycle.
	var isAsync int32
	if hr := vCOMCall(asyncPtr, 4, uintptr(unsafe.Pointer(&isAsync))); hr != vSOK || isAsync != 1 {
		t.Fatalf("GetAsyncMode = %d (hr=%#x), want 1", isAsync, hr)
	}
	if hr := vCOMCall(asyncPtr, 5, 0); hr != vSOK {
		t.Fatalf("StartOperation hr=%#x", hr)
	}
	var inOp int32
	if hr := vCOMCall(asyncPtr, 6, uintptr(unsafe.Pointer(&inOp))); hr != vSOK || inOp != 1 {
		t.Fatalf("InOperation = %d (hr=%#x), want 1", inOp, hr)
	}

	// SetData / GetData roundtrip for auxiliary shell format (simulating IDragSourceHelper).
	auxFmt := vRegisterFormat("LFLTestDragAux")
	auxSrc := winFormatEtc{Format: auxFmt, Aspect: vAspectContent, Index: -1, Tymed: vTymedHGlobal}
	auxMed := winStgMedium{Tymed: vTymedHGlobal, Handle: vGlobalBytes([]byte("aux-blob"))}
	if hr := vCOMCall(d.self, 7, uintptr(unsafe.Pointer(&auxSrc)), uintptr(unsafe.Pointer(&auxMed)), 1); hr != vSOK {
		t.Fatalf("SetData hr=%#x", hr)
	}
	var auxOut winStgMedium
	if hr := vCOMCall(d.self, 3, uintptr(unsafe.Pointer(&auxSrc)), uintptr(unsafe.Pointer(&auxOut))); hr != vSOK || auxOut.Handle == 0 {
		t.Fatalf("GetData(aux) hr=%#x handle=%#x", hr, auxOut.Handle)
	}
	procVReleaseStgMedium.Call(uintptr(unsafe.Pointer(&auxOut)))

	// EnumFormatEtc includes FileGroupDescriptorW, FileContents, Preferred DropEffect, and aux format.
	var enumPtr uintptr
	if hr := vCOMCall(d.self, 8, 1, uintptr(unsafe.Pointer(&enumPtr))); hr != vSOK || enumPtr == 0 {
		t.Fatalf("EnumFormatEtc hr=%#x", hr)
	}
	var fmts [8]winFormatEtc
	var fetched uint32
	vCOMCall(enumPtr, 3, 8, uintptr(unsafe.Pointer(&fmts[0])), uintptr(unsafe.Pointer(&fetched)))
	vCOMRelease(enumPtr)
	if fetched != 4 {
		t.Fatalf("EnumFormatEtc fetched = %d, want 4", fetched)
	}

	// GetData(CFSTR_FILEDESCRIPTORW) performs zero remote opens: delete the file
	// temporarily and verify descriptor retrieval still succeeds cleanly.
	fs.mu.Lock()
	savedAlpha := fs.files["/home/u/alpha.bin"]
	delete(fs.files, "/home/u/alpha.bin")
	fs.mu.Unlock()
	descFmt := winFormatEtc{Format: vCFFiledescW, Aspect: vAspectContent, Index: -1, Tymed: vTymedHGlobal}
	var descMed winStgMedium
	if hr := vCOMCall(d.self, 3, uintptr(unsafe.Pointer(&descFmt)), uintptr(unsafe.Pointer(&descMed))); hr != vSOK || descMed.Handle == 0 {
		t.Fatalf("GetData(FileGroupDescriptorW) hr=%#x", hr)
	}
	procVReleaseStgMedium.Call(uintptr(unsafe.Pointer(&descMed)))
	fs.mu.Lock()
	fs.files["/home/u/alpha.bin"] = savedAlpha
	fs.mu.Unlock()

	// Stream both files through marshaled MTA IStream proxies.
	readStream := func(index int, wantName string, want []byte) {
		t.Helper()
		fcFmt := winFormatEtc{Format: vCFFileContents, Aspect: vAspectContent, Index: int32(index), Tymed: vTymedStream}
		var med winStgMedium
		if hr := vCOMCall(d.self, 3, uintptr(unsafe.Pointer(&fcFmt)), uintptr(unsafe.Pointer(&med))); hr != vSOK || med.Tymed != vTymedStream || med.Handle == 0 {
			t.Fatalf("GetData(FileContents[%d]) hr=%#x tymed=%d handle=%#x", index, hr, med.Tymed, med.Handle)
		}
		defer vCOMRelease(med.Handle)

		var stat winStatStg
		if hr := vCOMCall(med.Handle, 12, uintptr(unsafe.Pointer(&stat)), 0); hr != vSOK {
			t.Fatalf("IStream::Stat[%d] hr=%#x", index, hr)
		}
		if stat.PwcsName != 0 {
			procVCoTaskMemFree.Call(stat.PwcsName)
		}
		if stat.Type != vStatTyStream || stat.CbSize != uint64(len(want)) {
			t.Fatalf("IStream::Stat[%d] type=%d size=%d, want %d", index, stat.Type, stat.CbSize, len(want))
		}
		var out bytes.Buffer
		chunk := make([]byte, 32<<10)
		for {
			var n uint32
			hr := vCOMCall(med.Handle, 3, uintptr(unsafe.Pointer(&chunk[0])), uintptr(len(chunk)), uintptr(unsafe.Pointer(&n)))
			if n > 0 {
				out.Write(chunk[:n])
			}
			if hr == vSFalse {
				break
			}
			if hr != vSOK {
				t.Fatalf("IStream::Read[%d] hr=%#x", index, hr)
			}
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("streamed[%d] %s len=%d, want %d", index, wantName, out.Len(), len(want))
		}
	}
	for i, e := range entries {
		want := payloadA
		if e.Name == "beta.txt" {
			want = payloadB
		}
		readStream(i, e.Name, want)
	}

	// EndOperation and release all refs -> maps must drain cleanly to zero.
	vCOMCall(asyncPtr, 7, vSOK, 0, vDropEffectCop)
	vCOMRelease(asyncPtr)
	vCOMRelease(d.self)

	// Allow MTA release cleanup to settle briefly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		vObjMu.Lock()
		remaining := len(vDataObjects) + len(vAsyncViews) + len(vFormatEnums) + len(vStreams)
		vObjMu.Unlock()
		if remaining == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	vObjMu.Lock()
	t.Fatalf("COM objects leaked: data=%d async=%d enum=%d streams=%d",
		len(vDataObjects), len(vAsyncViews), len(vFormatEnums), len(vStreams))
	vObjMu.Unlock()
}

func TestRenderDragPreviewImageProducesRGBA(t *testing.T) {
	single := renderDragPreviewImage(1)
	if single.Bounds().Dx() != 56 || single.Bounds().Dy() != 56 {
		t.Fatalf("single preview size = %v", single.Bounds())
	}
	multi := renderDragPreviewImage(12)
	if multi.Bounds().Dx() != 56 || multi.Bounds().Dy() != 56 {
		t.Fatalf("multi preview size = %v", multi.Bounds())
	}
	// Multi-file preview must render badge pixels different from single.
	diff := 0
	for i := range single.Pix {
		if single.Pix[i] != multi.Pix[i] {
			diff++
		}
	}
	if diff < 100 {
		t.Fatalf("multi-file preview barely differs from single: %d bytes", diff)
	}
}
