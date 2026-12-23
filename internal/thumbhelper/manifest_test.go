package thumbhelper

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func TestEmbeddedManifestAndStaticBinaries(t *testing.T) {
	p := NewProvider()
	if !p.Available() {
		m, err := p.Manifest()
		t.Fatalf("embedded provider unavailable: manifest=%+v err=%v", m, err)
	}
	m, err := p.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if m.Schema != 1 || m.Protocol != 1 || m.Version == "" || m.BuildID == "" {
		t.Fatalf("manifest identity = %+v", m)
	}
	if p.BuildID() != m.BuildID || p.Version() != m.Version {
		t.Fatalf("provider identity = %q/%q, manifest = %q/%q", p.Version(), p.BuildID(), m.Version, m.BuildID)
	}
	if m.BuildID != "lfl-thumb-1.0.0-r3" || m.Version != "1.0.0" {
		t.Fatalf("unexpected embedded helper build: %+v", m)
	}
	for arch, machine := range map[string]uint16{"amd64": 62, "arm64": 183} {
		target, ok := m.Targets[arch]
		if !ok {
			t.Fatalf("manifest missing %s target", arch)
		}
		data, target2, err := p.binaryForArch(arch)
		if err != nil {
			t.Fatalf("binaryForArch(%s): %v", arch, err)
		}
		if target2 != target {
			t.Fatalf("%s target mismatch: %+v vs %+v", arch, target2, target)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != target.SHA256 || int64(len(data)) != target.Size {
			t.Fatalf("%s embedded bytes do not match manifest", arch)
		}
		if len(data) < 64 || !bytes.Equal(data[:4], []byte{0x7f, 'E', 'L', 'F'}) || data[4] != 2 || data[5] != 1 {
			t.Fatalf("%s is not little-endian ELF64", arch)
		}
		elfType := binary.LittleEndian.Uint16(data[16:18])
		elfMachine := binary.LittleEndian.Uint16(data[18:20])
		if (elfType != 2 && elfType != 3) || elfMachine != machine {
			t.Fatalf("%s ELF type/machine = %d/%d, want static/dynamic executable machine %d", arch, elfType, elfMachine, machine)
		}
		// Static linkage: no PT_INTERP and no DT_NEEDED entry in PT_DYNAMIC.
		phoff := int(binary.LittleEndian.Uint32(data[32:36]))
		phentsize := int(binary.LittleEndian.Uint16(data[54:56]))
		phnum := int(binary.LittleEndian.Uint16(data[56:58]))
		if phentsize < 56 || phoff < 0 || phoff+phentsize*phnum > len(data) {
			t.Fatalf("%s invalid program headers", arch)
		}
		for i := 0; i < phnum; i++ {
			off := phoff + i*phentsize
			ptype := binary.LittleEndian.Uint32(data[off : off+4])
			if ptype == 3 { // PT_INTERP
				t.Fatalf("%s has PT_INTERP (dynamic executable)", arch)
			}
			if ptype == 2 { // PT_DYNAMIC
				dynOff := int(binary.LittleEndian.Uint64(data[off+8 : off+16]))
				dynSize := int(binary.LittleEndian.Uint64(data[off+32 : off+40]))
				if dynOff < 0 || dynSize < 0 || dynOff+dynSize > len(data) {
					t.Fatalf("%s invalid PT_DYNAMIC", arch)
				}
				for j := 0; j+16 <= dynSize; j += 16 {
					tag := binary.LittleEndian.Uint64(data[dynOff+j : dynOff+j+8])
					if tag == 0 {
						break
					}
					if tag == 1 { // DT_NEEDED
						t.Fatalf("%s has DT_NEEDED (not statically linked)", arch)
					}
				}
			}
		}
	}
	if _, _, err := p.binaryForArch("riscv64"); err == nil {
		t.Fatal("binaryForArch accepted an unsupported architecture")
	}
}

func TestEmbeddedProviderRejectsRootBeforeNetwork(t *testing.T) {
	p := NewProvider()
	cfg := ConnectConfig{
		Host: "127.0.0.1", Port: 1, Username: "root", AuthMethod: "password", Password: "x",
		PinnedHostKey: []byte{1}, PinnedKeyType: "ssh-ed25519", Settings: DefaultSettings(),
	}
	if _, err := p.Start(t.Context(), cfg); err == nil {
		t.Fatal("embedded provider started for root")
	}
}
